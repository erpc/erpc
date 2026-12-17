package data

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	RedisDriverName         = "redis"
	redisReverseIndexPrefix = "rvi"
)

var _ Connector = &RedisConnector{}

// zerologAdapter adapts zerolog to work with go-redis internal logger
type zerologAdapter struct {
	logger *zerolog.Logger
}

// Printf implements the internal.Logging interface for go-redis
func (z *zerologAdapter) Printf(ctx context.Context, format string, v ...interface{}) {
	// Parse and clean up the message
	msg := fmt.Sprintf(format, v...)

	// Remove trailing newline if present
	msg = strings.TrimSuffix(msg, "\n")

	// Detect error conditions in pubsub and other components
	if strings.Contains(msg, "discarding bad PubSub connection") ||
		strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset") {
		z.logger.Warn().Str("component", "redis").Msg(msg)
	} else {
		// Log other messages at trace level to reduce noise
		z.logger.Trace().Str("component", "redis").Msg(msg)
	}
}

type RedisConnector struct {
	id            string
	logger        *zerolog.Logger
	client        atomic.Pointer[redis.Client]
	initializer   *util.Initializer
	cfg           *common.RedisConnectorConfig
	pubsubManager *RedisPubSubManager
	appCtx        context.Context

	ttls        map[string]time.Duration
	initTimeout time.Duration
	getTimeout  time.Duration
	setTimeout  time.Duration
}

func init() {
	// Configure go-redis internal logger to use zerolog
	lg := log.Logger.With().Str("component", "redis").Logger()
	redis.SetLogger(&zerologAdapter{logger: &lg})
}

func NewRedisConnector(
	appCtx context.Context,
	logger *zerolog.Logger,
	id string,
	cfg *common.RedisConnectorConfig,
) (*RedisConnector, error) {
	lg := logger.With().Str("connector", id).Logger()
	lg.Debug().Interface("config", cfg).Msg("creating redis connector")

	connector := &RedisConnector{
		id:          id,
		logger:      &lg,
		cfg:         cfg,
		appCtx:      appCtx,
		ttls:        make(map[string]time.Duration),
		initTimeout: cfg.InitTimeout.Duration(),
		getTimeout:  cfg.GetTimeout.Duration(),
		setTimeout:  cfg.SetTimeout.Duration(),
	}

	// Create an initializer to manage (re)connecting to Redis.
	connector.initializer = util.NewInitializer(appCtx, &lg, nil) // pass config if needed

	// Define the redis connection task and let the Initializer handle retries.
	connectTask := util.NewBootstrapTask(fmt.Sprintf("redis-connect/%s", id), connector.connectTask)
	if err := connector.initializer.ExecuteTasks(appCtx, connectTask); err != nil {
		lg.Error().Err(err).Msg("failed to initialize redis connection on first attempt (will keep retrying in the background)")
		return connector, nil
	}

	return connector, nil
}

func (r *RedisConnector) Id() string {
	return r.id
}

// connectTask is the function that tries to establish a Redis connection (and pings to verify).
func (r *RedisConnector) connectTask(ctx context.Context) error {
	// First, check if existing connection is still healthy
	if old := r.client.Load(); old != nil {
		healthCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := old.Ping(healthCtx).Result()
		cancel()

		if err == nil {
			r.logger.Debug().Msg("existing Redis connection is healthy, skipping reconnection")
			return nil // Connection is healthy, no need to reconnect
		}
		r.logger.Debug().Err(err).Msg("existing Redis connection unhealthy, proceeding with reconnection")
	}

	var options *redis.Options
	var err error

	redisURI := strings.TrimSpace(r.cfg.URI)
	r.logger.Debug().Str("uri", util.RedactEndpoint(redisURI)).Msg("attempting to connect to Redis using provided URI")
	options, err = redis.ParseURL(redisURI)
	if err != nil {
		return common.NewTaskFatal(fmt.Errorf("failed to parse Redis URI: %w", err))
	}

	if r.initTimeout == 0 && options.DialTimeout > 0 {
		r.initTimeout = options.DialTimeout
	}
	// Ensure go-redis's DialTimeout doesn't cap the connection attempt shorter
	// than our initTimeout (go-redis defaults DialTimeout to 5s).
	if r.initTimeout > 0 && options.DialTimeout < r.initTimeout {
		options.DialTimeout = r.initTimeout
	}
	if r.getTimeout == 0 && options.ReadTimeout > 0 {
		r.getTimeout = options.ReadTimeout
	}
	if r.setTimeout == 0 && options.WriteTimeout > 0 {
		r.setTimeout = options.WriteTimeout
	}
	// go-redis bounds every command by min(ctx deadline, ReadTimeout), 5s when
	// unset: it cut a longer initTimeout, getTimeout or setTimeout (shared
	// state's default is fallbackTimeout). Raise it to cover them, never lower
	// it. WriteTimeout follows it when unset.
	if options.ReadTimeout == 0 {
		options.ReadTimeout = max(5*time.Second, r.initTimeout, r.getTimeout, r.setTimeout)
	}

	// Honor context deadlines on in-flight commands. go-redis v9 defaults
	// ContextTimeoutEnabled to false, where a ctx deadline only gates pool
	// acquisition and an in-flight read waits for the socket ReadTimeout —
	// so every WithTimeout wrapper in this file (getTimeout/setTimeout) and
	// the connector-failsafe timeout silently failed to bound a slow
	// command. ReadTimeout/WriteTimeout remain the safety net for
	// deadline-less contexts.
	options.ContextTimeoutEnabled = true

	/**
	* if tls.enabled: true in config → build a tls.Config and
	* apply or merge it.
	*
	* Otherwise, keep whatever came from the URI (rediss:// or none).
	* redis.ParseURL("rediss://…") inserts a minimal tls.Config whose only special bit is
	* InsecureSkipVerify = true (i.e. accept any server-cert)
	 */
	if cfgTLS := r.cfg.TLS; cfgTLS != nil && cfgTLS.Enabled {
		tlsConfig, err := common.CreateTLSConfig(cfgTLS)
		if err != nil {
			return common.NewTaskFatal(fmt.Errorf("failed to create TLS config: %w", err))
		}

		if options.TLSConfig == nil {
			// URI was redis:// — take YAML config wholesale.
			options.TLSConfig = tlsConfig
			r.logger.Debug().Msg("enabled TLS via YAML configuration")
		} else {
			// URI was rediss:// — merge YAML extras onto the baseline.
			if len(tlsConfig.Certificates) > 0 {
				options.TLSConfig.Certificates = tlsConfig.Certificates
				options.TLSConfig.InsecureSkipVerify = false
			}
			if tlsConfig.RootCAs != nil {
				options.TLSConfig.RootCAs = tlsConfig.RootCAs
				options.TLSConfig.InsecureSkipVerify = false
			}
			r.logger.Debug().Msg("merged YAML TLS certificates/CA into rediss:// config")
		}
	} else if options.TLSConfig != nil {
		r.logger.Debug().Msg("using TLS configuration implied by rediss:// URI (verify against system CAs or InsecureSkipVerify)")
	}

	if iam := r.cfg.IAMAuth; iam != nil && iam.Enabled {
		sess, err := createAWSSession(iam.Auth, iam.Region)
		if err != nil {
			return common.NewTaskFatal(fmt.Errorf("elasticache iam: failed to create AWS session: %w", err))
		}

		// CredentialsProviderContext is called on every new physical connection,
		// ensuring each connection gets a fresh (<15 min old) token.
		options.CredentialsProviderContext = newElastiCacheCredentialsProvider(sess, iam)
		// Clear any credentials that may have been embedded in the URI.
		options.Username = iam.UserID
		options.Password = ""

		options.ConnMaxLifetime = iamRedisConnMaxLifetime
		options.ConnMaxLifetimeJitter = iamRedisConnMaxLifetimeJitter

		r.logger.Info().
			Str("cacheName", iam.CacheName).
			Str("region", iam.Region).
			Str("userID", iam.UserID).
			Msg("Redis IAM auth enabled (ElastiCache)")
	}

	r.logger.Debug().Str("addr", options.Addr).Msg("attempting to connect to Redis")
	client := redis.NewClient(options)

	// Test the connection with Ping.
	ctx, cancel := context.WithTimeout(ctx, r.initTimeout)
	defer cancel()
	_, err = client.Ping(ctx).Result()
	if err != nil {
		if options.TLSConfig != nil && strings.Contains(err.Error(), "certificate") {
			errMsg := fmt.Sprintf("failed to connect to Redis with TLS enabled: %v.", err)
			if !options.TLSConfig.InsecureSkipVerify && options.TLSConfig.RootCAs == nil {
				errMsg += " Ensure the server certificate is valid and trusted by the system CAs, or provide a custom CA using 'tls.caFile'."
			} else if !options.TLSConfig.InsecureSkipVerify && options.TLSConfig.RootCAs != nil {
				errMsg += " Ensure the server certificate is valid and signed by the provided 'tls.caFile'."
			}
			if len(options.TLSConfig.Certificates) > 0 {
				errMsg += " Also verify the client certificate and key ('tls.certFile', 'tls.keyFile') if used."
			}
			return common.NewTaskFatal(errors.New(errMsg))
		}
		return err
	}

	// Readers load the client per call; a reconnect swaps it atomically.
	if old := r.client.Swap(client); old != nil {
		_ = old.Close()
	}

	// Handle pubsub manager - create once and let it handle reconnections
	if r.pubsubManager == nil {
		// First time initialization
		r.pubsubManager = NewRedisPubSubManager(r.appCtx, r.logger, r)
	}
	// Manager will detect the client change and reconnect internally

	r.logger.Info().Str("addr", options.Addr).Msg("successfully connected to Redis") // Use options.Addr for logging consistency
	return nil
}

// markConnectionAsLostIfNecessary sets the connection task's state to "failed" so that the Initializer triggers a retry.
func (r *RedisConnector) markConnectionAsLostIfNecessary(err error) {
	if r.initializer == nil {
		return
	}
	if err == nil {
		return
	}
	if err == redis.Nil || err == redis.TxFailedErr {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
		return
	}

	// Let go-redis handle temporary network issues, timeouts, and retries internally
	errStr := err.Error()

	// Only trigger reconnection for critical connection failures
	if strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "no such host") ||
		strings.Contains(errStr, "network is unreachable") ||
		strings.Contains(errStr, "connection reset by peer") ||
		strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "invalid connection") ||
		strings.Contains(errStr, "connection closed") {

		// Add some backoff to reduce pressure
		r.logger.Warn().Err(err).Msg("detected critical connection failure, marking for reconnection")
		r.initializer.MarkTaskAsFailed(fmt.Sprintf("redis-connect/%s", r.id), fmt.Errorf("critical connection failure: %w", err))
		return
	}

	// For other errors, just log and let go-redis handle internally
	r.logger.Debug().Err(err).Msg("redis operation failed, letting go-redis handle internally")
}

// checkReady returns an error if Redis is not in a ready state.
func (r *RedisConnector) checkReady() error {
	if r.initializer == nil {
		return fmt.Errorf("initializer not set")
	}
	state := r.initializer.State()
	if state != util.StateReady {
		return fmt.Errorf("redis is not connected (state: %s), errors: %v", state.String(), r.initializer.Errors())
	}
	if r.client.Load() == nil {
		return fmt.Errorf("redis client not initialized yet")
	}
	return nil
}

// Set stores a key-value pair in Redis with an optional TTL. Returns early if Redis is not ready.
func (r *RedisConnector) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Set")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
			attribute.Int("value_size", len(value)),
		)
	}

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}

	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	if len(value) < 1024 {
		r.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Int("len", len(value)).Msg("writing value to Redis")
	} else {
		r.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Int("len", len(value)).Msg("writing value to Redis")
	}

	ctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	duration := time.Duration(0)
	if ttl != nil && *ttl > 0 {
		duration = *ttl
	}

	if err := r.client.Load().Set(ctx, key, value, duration).Err(); err != nil {
		r.logger.Warn().Err(err).Str("key", key).Msg("failed to SET in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return err
	}

	/**
	 * TODO Find a better way to store a reverse index for cache entries with unknown block ref (*):
	 */
	if strings.HasPrefix(partitionKey, "evm:") && !strings.HasSuffix(partitionKey, "*") {
		// Maintain a reverse index for fast wildcard lookups (idx_reverse) similar to Memory connector.
		// Only index EVM partition keys that are not already wildcarded.
		if wildcardPartitionKey, ok := reverseIndexWildcardKey(ctx, partitionKey); ok {
			reverseKey := fmt.Sprintf("%s#%s#%s", redisReverseIndexPrefix, wildcardPartitionKey, rangeKey)
			// Best-effort: log on error but do not fail the primary SET.
			if err := r.client.Load().Set(ctx, reverseKey, partitionKey, duration).Err(); err != nil {
				r.logger.Warn().Err(err).Str("key", reverseKey).Msg("failed to SET reverse index in Redis")
			}
		}
	}

	return nil
}

// Get retrieves a value from Redis. If wildcard, retrieves the first matching key. Returns early if not ready.
func (r *RedisConnector) Get(ctx context.Context, index, partitionKey, rangeKey string, _ interface{}) ([]byte, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Get",
		trace.WithAttributes(
			attribute.String("index", index),
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
		),
	)
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	// If the caller specifies the special index "idx_reverse" and the partitionKey contains a wildcard
	// we attempt to resolve the concrete partition key through the reverse index (to avoid SCAN).
	if index == ConnectorReverseIndex && strings.HasSuffix(partitionKey, "*") {
		revKey := fmt.Sprintf("%s#%s#%s", redisReverseIndexPrefix, partitionKey, rangeKey)
		lookupCtx, lookupCancel := context.WithTimeout(ctx, r.getTimeout)
		revPartitionKey, revErr := r.client.Load().Get(lookupCtx, revKey).Result()
		lookupCancel()
		if revErr != nil {
			r.logger.Debug().Err(revErr).Str("key", revKey).Msg("failed to GET reverse index in Redis")
			r.markConnectionAsLostIfNecessary(revErr)
			common.SetTraceSpanError(span, revErr)
		}
		// Replace wildcard partitionKey with the resolved concrete value if found
		// otherwise we will continue with the original partitionKey for lookup.
		if revPartitionKey != "" {
			partitionKey = revPartitionKey

			// Verify the resolved key still exists and hasn't expired
			// This handles the edge case where reverse index points to an expired key
			resolvedKey := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
			ttlCtx, ttlCancel := context.WithTimeout(ctx, r.getTimeout)
			ttl, ttlErr := r.client.Load().TTL(ttlCtx, resolvedKey).Result()
			ttlCancel()

			if ttlErr != nil {
				r.logger.Debug().Err(ttlErr).Str("key", resolvedKey).Msg("failed to check TTL for resolved key")
			} else if ttl == -2*time.Second {
				// Key doesn't exist (Redis returns -2 when key doesn't exist); treat as a miss
				r.logger.Debug().Str("key", resolvedKey).Msg("resolved key from reverse index no longer exists")
				err := common.NewErrRecordNotFound(partitionKey, rangeKey, RedisDriverName)
				common.SetTraceSpanError(span, err)
				return nil, err
			} else if ttl == -1*time.Second {
				// Key exists but has no TTL (persistent key), which is fine
				r.logger.Trace().Str("key", resolvedKey).Msg("resolved key has no TTL (persistent)")
			} else if ttl > 0 {
				// Key exists and has TTL, which is fine
				r.logger.Trace().Str("key", resolvedKey).Dur("ttl", ttl).Msg("resolved key still valid")
			}
		}
	}

	// Construct the final key and continue with the regular retrieval path.
	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)

	ctx, cancel := context.WithTimeout(ctx, r.getTimeout)
	defer cancel()

	r.logger.Trace().Str("key", key).Msg("getting item from Redis")
	value, err := r.client.Load().Get(ctx, key).Bytes()
	if err == redis.Nil {
		err = common.NewErrRecordNotFound(partitionKey, rangeKey, RedisDriverName)
		common.SetTraceSpanError(span, err)
		return nil, err
	} else if err != nil {
		r.logger.Warn().Err(err).Str("key", key).Msg("failed to GET in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return nil, err
	}
	if len(value) < 1024 {
		r.logger.Debug().Str("key", key).Int("len", len(value)).Msg("received item from Redis")
	} else {
		r.logger.Debug().Str("key", key).Int("len", len(value)).Msg("received item from Redis")
	}

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.Int("value_size", len(value)),
		)
	}

	return value, nil
}

// Lock takes lockKey with SET NX for ttl. While another holder has it, Lock
// tries again every lockRetryInterval for up to wait; any other error ends it
// at once. setTimeout bounds each try; ctx bounds each try and the whole call.
func (r *RedisConnector) Lock(ctx context.Context, lockKey string, ttl, wait time.Duration) (DistributedLock, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Lock",
		trace.WithAttributes(
			attribute.String("lock_key", lockKey),
			attribute.Int64("ttl_ms", ttl.Milliseconds()),
			attribute.Int64("wait_ms", wait.Milliseconds()),
		),
	)
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	retryInterval := 500 * time.Millisecond
	if r.cfg != nil && r.cfg.LockRetryInterval.Duration() > 0 {
		retryInterval = r.cfg.LockRetryInterval.Duration()
	}

	r.logger.Debug().Str("key", lockKey).Dur("ttl", ttl).Dur("wait", wait).Dur("retryInterval", retryInterval).Msg("attempting to acquire distributed lock")

	// One idempotent SET NX per try, each bounded by setTimeout: a held lock
	// costs one round trip and nothing to undo; a go-redis retry of a try
	// whose reply was lost finds our own token and holds the lock. A try that
	// errors after the server set the key leaves it to expire at ttl. One
	// client, so no quorum to reach.
	token := rand.Text()
	giveUp := time.Now().Add(wait)
	for {
		tryCtx, tryCancel := context.WithTimeout(ctx, r.setTimeout)
		got, err := redisLockScript.Run(tryCtx, r.client.Load(), []string{redisLockKey(lockKey)}, token, ttl.Milliseconds()).Int64()
		tryCancel()
		if err == nil && got == 1 {
			break
		}
		taken := err == nil
		if taken {
			err = errors.New("lock already taken")
			if !time.Now().Add(retryInterval).After(giveUp) {
				select {
				case <-time.After(retryInterval):
					continue
				case <-ctx.Done():
				}
			}
		}
		common.SetTraceSpanError(span, err)
		if ctx.Err() != nil {
			r.logger.Warn().Err(err).Str("key", lockKey).Msgf("failed to acquire lock; parent context cancelled or deadline exceeded: %v", ctx.Err())
			return nil, fmt.Errorf("failed to acquire lock for key '%s': %w", lockKey, ctx.Err())
		}
		if taken {
			r.logger.Debug().Str("key", lockKey).Dur("wait", wait).Msg("lock still held by another instance")
		} else {
			r.logger.Warn().Err(err).Str("key", lockKey).Msg("failed to acquire lock")
			r.markConnectionAsLostIfNecessary(err)
		}
		return nil, fmt.Errorf("failed to acquire lock for key '%s': %w", lockKey, err)
	}

	r.logger.Info().Str("key", lockKey).Dur("ttl", ttl).Msg("distributed lock acquired")

	return &redisLock{
		connector: r,
		key:       lockKey,
		token:     token,
	}, nil
}

func redisLockKey(lockKey string) string {
	return "lock:" + lockKey
}

// redisLockScript sets the lock to this holder's token unless another holder
// has it: 1 when the key holds the token, 0 when it holds another.
var redisLockScript = redis.NewScript(`
if redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2], "NX") then
	return 1
end
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return 1
end
return 0
`)

// WatchCounterInt64 watches a counter in Redis. Returns a channel of updates and a cleanup function.
// Callers of this method are responsible to re-try the operation if "values" channel is closed.
func (r *RedisConnector) WatchCounterInt64(ctx context.Context, key string) (<-chan CounterInt64State, func(), error) {
	r.logger.Debug().Str("key", key).Msg("trying to watch counter int64 in Redis")
	if err := r.checkReady(); err != nil {
		return nil, nil, err
	}

	// Ensure pubsub manager is initialized
	if r.pubsubManager == nil {
		return nil, nil, fmt.Errorf("pubsub manager not initialized")
	}

	// Subscribe through the centralized manager
	return r.pubsubManager.Subscribe(key)
}

// PublishCounterInt64 publishes a counter value to Redis.
func (r *RedisConnector) PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error {
	ctx, span := common.StartSpan(ctx, "RedisConnector.PublishCounterInt64",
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

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}

	payload, err := common.SonicCfg.Marshal(value)
	if err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}

	r.logger.Debug().
		Str("key", key).
		Int64("value", value.Value).
		Int64("updatedAt", value.UpdatedAt).
		Str("updatedBy", value.UpdatedBy).
		Msg("publishing counter update to redis")

	err = r.client.Load().Publish(ctx, "counter:"+key, payload).Err()
	if err != nil {
		common.SetTraceSpanError(span, err)
	}
	r.logger.Debug().Str("key", key).Int64("value", value.Value).Msg("published counter update to redis")
	return err
}

var _ HeadMeshConnector = (*RedisConnector)(nil)

// redisAcquireHeadLeaseScript atomically claims or renews a single-pod poller
// lease: returns 1 when KEYS[1] was absent or already owned by ARGV[1] (and sets
// PX = ARGV[2] ms), or 0 when another replica holds the lease.
var redisAcquireHeadLeaseScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == false or cur == ARGV[1] then
	redis.call("SET", KEYS[1], ARGV[1], "PX", ARGV[2])
	return 1
end
return 0
`)

func (r *RedisConnector) WatchSharedHead(ctx context.Context, key string) (<-chan SharedHeadState, func(), error) {
	if err := r.checkReady(); err != nil {
		return nil, nil, err
	}
	if r.pubsubManager == nil {
		return nil, nil, fmt.Errorf("pubsub manager not initialized")
	}
	return r.pubsubManager.SubscribeHead(key)
}

func (r *RedisConnector) PublishSharedHead(ctx context.Context, key string, state SharedHeadState, ttl time.Duration) error {
	ctx, span := common.StartSpan(ctx, "RedisConnector.PublishSharedHead",
		trace.WithAttributes(attribute.String("key", key)),
	)
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}
	payload, err := common.SonicCfg.Marshal(state)
	if err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	pctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	client := r.client.Load()
	pipe := client.Pipeline()
	pipe.Set(pctx, "head:"+key, payload, ttl)
	pipe.Publish(pctx, "head:"+key, payload)
	if _, err := pipe.Exec(pctx); err != nil {
		common.SetTraceSpanError(span, err)
		r.markConnectionAsLostIfNecessary(err)
		return err
	}
	return nil
}

func (r *RedisConnector) TryAcquireHeadLease(ctx context.Context, key string, owner string, ttl time.Duration) (bool, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.TryAcquireHeadLease",
		trace.WithAttributes(attribute.String("key", key)),
	)
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return false, err
	}
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	lctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	res, err := redisAcquireHeadLeaseScript.Run(lctx, r.client.Load(), []string{"headlease:" + key}, owner, ttl.Milliseconds()).Int64()
	if err != nil {
		common.SetTraceSpanError(span, err)
		r.markConnectionAsLostIfNecessary(err)
		return false, err
	}
	return res == 1, nil
}

var _ DistributedLock = &redisLock{}

// redisUnlockScript deletes the lock only while it still holds this holder's
// token: -1 when it expired, 0 when another holder has it now.
var redisUnlockScript = redis.NewScript(`
local val = redis.call("GET", KEYS[1])
if val == ARGV[1] then
	return redis.call("DEL", KEYS[1])
elseif val == false then
	return -1
end
return 0
`)

type redisLock struct {
	connector *RedisConnector
	key       string
	token     string
}

func (l *redisLock) IsNil() bool {
	return l == nil || l.token == ""
}

func (l *redisLock) Unlock(ctx context.Context) error {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Unlock",
		trace.WithAttributes(
			attribute.String("lock_key", l.key),
		),
	)
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, l.connector.setTimeout)
	defer cancel()
	status, err := redisUnlockScript.Run(ctx, l.connector.client.Load(), []string{redisLockKey(l.key)}, l.token).Int64()
	switch {
	case err != nil:
		err = fmt.Errorf("error releasing lock: %w", err)
	case status == -1:
		err = errors.New("error releasing lock: lock was already expired")
	case status == 0:
		err = errors.New("failed to release lock: another holder has it")
	}
	if err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}
	l.connector.logger.Trace().Str("key", l.key).Msg("distributed lock released")
	return nil
}

func (r *RedisConnector) Delete(ctx context.Context, partitionKey, rangeKey string) error {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Delete")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("partition_key", partitionKey),
			attribute.String("range_key", rangeKey),
		)
	}

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return err
	}

	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	r.logger.Debug().Str("partitionKey", partitionKey).Str("rangeKey", rangeKey).Msg("deleting from Redis")

	ctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	// Delete main key
	if err := r.client.Load().Del(ctx, key).Err(); err != nil {
		r.logger.Warn().Err(err).Str("key", key).Msg("failed to DELETE in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return err
	}

	// Clean up reverse index if Set would have written one. Same
	// WithReverseIndex ctx as Set — without it the rvi# companion leaks.
	if strings.HasPrefix(partitionKey, "evm:") && !strings.HasSuffix(partitionKey, "*") {
		if wildcardPartitionKey, ok := reverseIndexWildcardKey(ctx, partitionKey); ok {
			reverseKey := fmt.Sprintf("%s#%s#%s", redisReverseIndexPrefix, wildcardPartitionKey, rangeKey)
			// Best-effort: log on error but do not fail the primary DELETE
			if err := r.client.Load().Del(ctx, reverseKey).Err(); err != nil {
				r.logger.Warn().Err(err).Str("key", reverseKey).Msg("failed to DELETE reverse index in Redis")
			}
		}
	}

	return nil
}

// Expire atomically refreshes the TTL of an existing Redis key without modifying
// its value or recreating a deleted key. Returns false when the key does not exist.
func (r *RedisConnector) Expire(ctx context.Context, partitionKey, rangeKey string, ttl time.Duration) (bool, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.Expire")
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return false, err
	}
	if ttl <= 0 {
		return false, nil
	}

	key := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	ctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	updated, err := r.client.Load().PExpire(ctx, key, ttl).Result()
	if err != nil {
		r.logger.Warn().Err(err).Str("key", key).Msg("failed to PEXPIRE in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return false, err
	}
	return updated, nil
}

var redisCompareAndSetScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == ARGV[2] then
	return 1
end
if cur ~= ARGV[1] then
	return 0
end
local ttlMs = tonumber(ARGV[3])
if ttlMs and ttlMs > 0 then
	redis.call("SET", KEYS[1], ARGV[2], "PX", ttlMs)
else
	redis.call("SET", KEYS[1], ARGV[2])
end
return 1
`)

var redisCompareAndSetFencedScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur == ARGV[2] then
	return 1
end
if redis.call("GET", KEYS[2]) ~= ARGV[4] then
	return -1
end
if cur ~= ARGV[1] then
	return 0
end
local ttlMs = tonumber(ARGV[3])
if ttlMs and ttlMs > 0 then
	redis.call("SET", KEYS[1], ARGV[2], "PX", ttlMs)
else
	redis.call("SET", KEYS[1], ARGV[2])
end
return 1
`)

// CompareAndSet atomically replaces partitionKey:rangeKey with newValue (and ttl)
// only if the current stored value equals expectedOld and, when lock is non-nil,
// the Redis lock key still holds this holder's token. If the stored value already
// equals newValue (which callers tag with a unique commit ID), the call succeeds
// idempotently without writing—even if the lease expired after the write landed
// and before the retry—while every actual write strictly requires a valid fence.
func (r *RedisConnector) CompareAndSet(
	ctx context.Context,
	partitionKey, rangeKey string,
	expectedOld, newValue []byte,
	ttl time.Duration,
	lock DistributedLock,
) (bool, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.CompareAndSet")
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return false, err
	}

	valKey := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	ttlMs := ttl.Milliseconds()
	if ttl > 0 && ttlMs <= 0 {
		ttlMs = 1
	}

	ctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	var (
		status int64
		err    error
	)
	if lock != nil && !lock.IsNil() {
		rl, ok := lock.(*redisLock)
		if !ok || rl.token == "" {
			return false, ErrLockFenceLost
		}
		status, err = redisCompareAndSetFencedScript.Run(
			ctx,
			r.client.Load(),
			[]string{valKey, redisLockKey(rl.key)},
			expectedOld,
			newValue,
			ttlMs,
			rl.token,
		).Int64()
	} else {
		status, err = redisCompareAndSetScript.Run(
			ctx,
			r.client.Load(),
			[]string{valKey},
			expectedOld,
			newValue,
			ttlMs,
		).Int64()
	}
	if err != nil {
		r.logger.Warn().Err(err).Str("key", valKey).Msg("failed to CompareAndSet in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return false, err
	}
	switch status {
	case 1:
		return true, nil
	case -1:
		return false, ErrLockFenceLost
	default:
		return false, nil
	}
}

var redisCompareAndDeleteScript = redis.NewScript(`
local cur = redis.call("GET", KEYS[1])
if cur ~= ARGV[1] then
	return 0
end
redis.call("DEL", KEYS[1])
return 1
`)

var redisCompareAndDeleteFencedScript = redis.NewScript(`
if redis.call("GET", KEYS[2]) ~= ARGV[2] then
	return -1
end
local cur = redis.call("GET", KEYS[1])
if cur ~= ARGV[1] then
	return 0
end
redis.call("DEL", KEYS[1])
return 1
`)

// CompareAndDelete atomically deletes partitionKey:rangeKey only if the current
// stored value equals expectedOld and, when lock is non-nil, the Redis lock key
// still holds this holder's token.
func (r *RedisConnector) CompareAndDelete(
	ctx context.Context,
	partitionKey, rangeKey string,
	expectedOld []byte,
	lock DistributedLock,
) (bool, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.CompareAndDelete")
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return false, err
	}

	valKey := fmt.Sprintf("%s:%s", partitionKey, rangeKey)
	ctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()

	var (
		status int64
		err    error
	)
	if lock != nil && !lock.IsNil() {
		rl, ok := lock.(*redisLock)
		if !ok || rl.token == "" {
			return false, ErrLockFenceLost
		}
		status, err = redisCompareAndDeleteFencedScript.Run(
			ctx,
			r.client.Load(),
			[]string{valKey, redisLockKey(rl.key)},
			expectedOld,
			rl.token,
		).Int64()
	} else {
		status, err = redisCompareAndDeleteScript.Run(
			ctx,
			r.client.Load(),
			[]string{valKey},
			expectedOld,
		).Int64()
	}
	if err != nil {
		r.logger.Warn().Err(err).Str("key", valKey).Msg("failed to CompareAndDelete in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return false, err
	}
	switch status {
	case 1:
		return true, nil
	case -1:
		return false, ErrLockFenceLost
	default:
		return false, nil
	}
}

func (r *RedisConnector) List(ctx context.Context, index string, limit int, paginationToken string) ([]KeyValuePair, string, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.List")
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("index", index),
			attribute.Int("limit", limit),
		)
	}

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return nil, "", err
	}

	ctx, cancel := context.WithTimeout(ctx, r.getTimeout)
	defer cancel()

	// Use SCAN for efficient pagination
	cursor := uint64(0)
	if paginationToken != "" {
		var err error
		cursor, err = strconv.ParseUint(paginationToken, 10, 64)
		if err != nil {
			return nil, "", fmt.Errorf("invalid pagination token: %w", err)
		}
	}

	// Determine the pattern to scan for
	pattern := "*"
	if index == ConnectorReverseIndex {
		pattern = redisReverseIndexPrefix + "#*"
	}

	keys, nextCursor, err := r.client.Load().Scan(ctx, cursor, pattern, int64(limit)).Result()
	if err != nil {
		r.logger.Warn().Err(err).Msg("failed to SCAN in Redis")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return nil, "", err
	}

	results := make([]KeyValuePair, 0, len(keys))

	// Get values for all keys in a pipeline for efficiency
	pipe := r.client.Load().Pipeline()
	cmds := make([]*redis.StringCmd, len(keys))
	for i, key := range keys {
		cmds[i] = pipe.Get(ctx, key)
	}

	_, err = pipe.Exec(ctx)
	if err != nil && err != redis.Nil {
		r.logger.Warn().Err(err).Msg("failed to execute pipeline in Redis List")
		r.markConnectionAsLostIfNecessary(err)
		common.SetTraceSpanError(span, err)
		return nil, "", err
	}

	for i, cmd := range cmds {
		value, err := cmd.Bytes()
		if err == redis.Nil {
			continue // Key was deleted between SCAN and GET
		}
		if err != nil {
			r.logger.Warn().Err(err).Str("key", keys[i]).Msg("failed to GET key value in Redis List")
			continue
		}

		// Parse the key to extract partition and range keys
		var partitionKey, rangeKey string
		if index == ConnectorReverseIndex && strings.HasPrefix(keys[i], redisReverseIndexPrefix+"#") {
			// For reverse index keys: rvi#partitionKey#rangeKey
			parts := strings.SplitN(keys[i], "#", 3)
			if len(parts) == 3 {
				partitionKey = parts[1]
				rangeKey = parts[2]
			}
		} else {
			// For regular keys: partitionKey:rangeKey. Only API keys are listed,
			// and their range key holds no ':' while the key itself may.
			if sep := strings.LastIndex(keys[i], ":"); sep > 0 {
				partitionKey = keys[i][:sep]
				rangeKey = keys[i][sep+1:]
			}
		}

		if partitionKey != "" && rangeKey != "" {
			results = append(results, KeyValuePair{
				PartitionKey: partitionKey,
				RangeKey:     rangeKey,
				Value:        value,
			})
		}
	}

	nextToken := ""
	if nextCursor != 0 {
		nextToken = strconv.FormatUint(nextCursor, 10)
	}

	return results, nextToken, nil
}

const redisPurgeScanCount = 500

// DeleteByPattern SCAN+UNLINKs main keys and rvi# companions matching opts.
// When UnsuffixedOnly is set, post-filters SCAN hits so unsuffixed network
// patterns do not delete cacheKeySuffix siblings.
func (r *RedisConnector) DeleteByPattern(ctx context.Context, opts PatternDeleteOpts) (int64, int64, error) {
	ctx, span := common.StartSpan(ctx, "RedisConnector.DeleteByPattern")
	defer span.End()

	if err := r.checkReady(); err != nil {
		common.SetTraceSpanError(span, err)
		return 0, 0, err
	}

	var matched, deleted int64
	patterns := append([]string{}, opts.MainPatterns...)
	patterns = append(patterns, opts.RviPatterns...)

	for _, pattern := range patterns {
		m, d, err := r.scanUnlinkPattern(ctx, pattern, opts)
		matched += m
		deleted += d
		if err != nil {
			common.SetTraceSpanError(span, err)
			return matched, deleted, err
		}
	}
	return matched, deleted, nil
}

// escapeRedisScanPattern doubles backslashes so Redis MATCH treats them as
// literals (keys may contain CachePartitionKey escapes like \:). Intentional
// '*' wildcards are left alone.
func escapeRedisScanPattern(pattern string) string {
	return strings.ReplaceAll(pattern, `\`, `\\`)
}

func (r *RedisConnector) scanUnlinkPattern(ctx context.Context, pattern string, opts PatternDeleteOpts) (int64, int64, error) {
	var matched, deleted int64
	var cursor uint64
	scanPattern := escapeRedisScanPattern(pattern)
	for {
		keys, next, err := r.client.Load().Scan(ctx, cursor, scanPattern, redisPurgeScanCount).Result()
		if err != nil {
			r.markConnectionAsLostIfNecessary(err)
			return matched, deleted, fmt.Errorf("redis SCAN %q: %w", scanPattern, err)
		}

		batch := make([]string, 0, len(keys))
		for _, key := range keys {
			if opts.UnsuffixedOnly {
				if !matchUnsuffixedMainKey(opts.NetworkId, key, opts.Method) {
					continue
				}
			} else if opts.Method != "" && !physicalKeyMatchesMethod(key, opts.Method) {
				// SCAN patterns use method:* and would otherwise over-match
				// colon-bearing SVM methods (custom vs custom:method).
				continue
			}
			batch = append(batch, key)
		}
		matched += int64(len(batch))

		if !opts.DryRun && len(batch) > 0 {
			// UNLINK is non-blocking; fall back to DEL if unavailable.
			n, err := r.client.Load().Unlink(ctx, batch...).Result()
			if err != nil {
				n2, err2 := r.client.Load().Del(ctx, batch...).Result()
				if err2 != nil {
					r.markConnectionAsLostIfNecessary(err2)
					return matched, deleted, fmt.Errorf("redis UNLINK/DEL: %w", err2)
				}
				deleted += n2
			} else {
				deleted += n
			}
		}

		cursor = next
		if cursor == 0 {
			break
		}
	}
	return matched, deleted, nil
}

// PublishRaw publishes opaque bytes to a Redis pub/sub channel.
func (r *RedisConnector) PublishRaw(ctx context.Context, channel string, payload []byte) error {
	if err := r.checkReady(); err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, r.setTimeout)
	defer cancel()
	if err := r.client.Load().Publish(pctx, channel, payload).Err(); err != nil {
		r.markConnectionAsLostIfNecessary(err)
		return err
	}
	return nil
}

// SubscribeRaw subscribes to a Redis pub/sub channel and delivers raw payload
// bytes until ctx or the returned cleanup function is called.
func (r *RedisConnector) SubscribeRaw(ctx context.Context, channel string) (<-chan []byte, func(), error) {
	if err := r.checkReady(); err != nil {
		return nil, nil, err
	}
	client := r.client.Load()
	ps := client.Subscribe(ctx, channel)
	if _, err := ps.Receive(ctx); err != nil {
		_ = ps.Close()
		r.markConnectionAsLostIfNecessary(err)
		return nil, nil, err
	}
	out := make(chan []byte, 256)
	subCtx, cancel := context.WithCancel(ctx)
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			cancel()
			_ = ps.Close()
		})
	}
	go func() {
		defer close(out)
		defer cleanup()
		ch := ps.Channel()
		for {
			select {
			case <-subCtx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				payload := []byte(msg.Payload)
				select {
				case out <- payload:
				default:
				}
			}
		}
	}()
	return out, cleanup, nil
}

