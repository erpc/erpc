package data

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/erpc/erpc/common"
)

const (
	defaultRateLimiterPoolSize      = 8
	defaultRateLimiterInitTimeout   = 5 * time.Second
	defaultRateLimiterGetTimeout    = time.Second
	minRateLimiterSocketTimeout     = 2 * time.Second
)

// NewRedisRateLimitClient creates a bounded go-redis client for the eRPC
// distributed rate limiter, supporting both standard URI/address configs and
// AWS ElastiCache IAM authentication.
//
// Compared to radix/v3's default pool (which dials unbounded overflow
// connections after 1s on an empty pool and lacks context cancellation), this
// client enforces MaxActiveConns == PoolSize, disables automatic command
// retries (so rate-limit checks fail fast to Store.OnFailure without double-
// counting), and honors context deadlines on pool wait and I/O.
func NewRedisRateLimitClient(ctx context.Context, cfg *common.RedisConnectorConfig) (*goredis.Client, error) {
	options, initTimeout, err := buildRedisRateLimitOptions(cfg)
	if err != nil {
		return nil, err
	}

	client := goredis.NewClient(options)

	pingCtx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("rate-limiter redis ping: %w", err)
	}

	return client, nil
}

func buildRedisRateLimitOptions(cfg *common.RedisConnectorConfig) (*goredis.Options, time.Duration, error) {
	if cfg == nil {
		return nil, 0, fmt.Errorf("rate-limiter redis: config is nil")
	}

	var options *goredis.Options
	var err error

	uri := strings.TrimSpace(cfg.URI)
	addr := strings.TrimSpace(cfg.Addr)
	switch {
	case uri != "":
		if strings.Contains(uri, "://") {
			options, err = goredis.ParseURL(uri)
			if err != nil {
				return nil, 0, fmt.Errorf("rate-limiter redis: parse URI: %w", err)
			}
		} else {
			options = &goredis.Options{
				Addr:     uri,
				Username: cfg.Username,
				Password: cfg.Password,
				DB:       cfg.DB,
			}
		}
	case addr != "":
		options = &goredis.Options{
			Addr:     addr,
			Username: cfg.Username,
			Password: cfg.Password,
			DB:       cfg.DB,
		}
	default:
		return nil, 0, fmt.Errorf("rate-limiter redis: neither uri nor addr is set")
	}

	// Apply explicit username/password when provided outside the URI.
	if cfg.Username != "" && options.Username == "" {
		options.Username = cfg.Username
	}
	if cfg.Password != "" && options.Password == "" {
		options.Password = cfg.Password
	}
	if cfg.DB != 0 && options.DB == 0 {
		options.DB = cfg.DB
	}

	poolSize := cfg.ConnPoolSize
	if poolSize <= 0 {
		poolSize = defaultRateLimiterPoolSize
	}
	initTimeout := cfg.InitTimeout.Duration()
	if initTimeout <= 0 {
		initTimeout = defaultRateLimiterInitTimeout
	}
	getTimeout := cfg.GetTimeout.Duration()
	if getTimeout <= 0 {
		getTimeout = defaultRateLimiterGetTimeout
	}
	socketTimeout := max(minRateLimiterSocketTimeout, getTimeout)

	options.PoolSize = poolSize
	options.MaxActiveConns = poolSize
	options.MaxRetries = -1
	options.ContextTimeoutEnabled = true
	options.DialTimeout = initTimeout
	options.ReadTimeout = socketTimeout
	options.WriteTimeout = socketTimeout
	options.PoolTimeout = socketTimeout

	if cfg.TLS != nil && cfg.TLS.Enabled {
		tlsConfig, err := common.CreateTLSConfig(cfg.TLS)
		if err != nil {
			return nil, 0, fmt.Errorf("rate-limiter redis: build TLS config: %w", err)
		}
		if options.TLSConfig == nil {
			options.TLSConfig = tlsConfig
		} else {
			if len(tlsConfig.Certificates) > 0 {
				options.TLSConfig.Certificates = tlsConfig.Certificates
				options.TLSConfig.InsecureSkipVerify = false
			}
			if tlsConfig.RootCAs != nil {
				options.TLSConfig.RootCAs = tlsConfig.RootCAs
				options.TLSConfig.InsecureSkipVerify = false
			}
		}
	}

	if iam := cfg.IAMAuth; iam != nil && iam.Enabled {
		sess, err := createAWSSession(iam.Auth, iam.Region)
		if err != nil {
			return nil, 0, fmt.Errorf("elasticache iam rate-limiter: create AWS session: %w", err)
		}
		if options.TLSConfig == nil {
			options.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		options.CredentialsProviderContext = newElastiCacheCredentialsProvider(sess, iam)
		options.Username = iam.UserID
		options.Password = ""
		options.ConnMaxLifetime = iamRedisConnMaxLifetime
		options.ConnMaxLifetimeJitter = iamRedisConnMaxLifetimeJitter
	}

	return options, initTimeout, nil
}
