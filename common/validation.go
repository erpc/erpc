package common

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/grafana/sobek"
	"github.com/rs/zerolog/log"
)

func (c *Config) Validate() error {
	if c.Server != nil {
		if err := c.Server.Validate(); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("server config is required")
	}
	if c.HealthCheck != nil {
		if err := c.HealthCheck.Validate(); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("healthCheck config is required")
	}
	if c.Metrics != nil {
		if err := c.Metrics.Validate(); err != nil {
			return err
		}
	}
	if c.Admin != nil {
		if err := c.Admin.Validate(); err != nil {
			return err
		}
	}
	if c.Database != nil {
		if err := c.Database.Validate(); err != nil {
			return err
		}
	}
	if c.Mesh != nil {
		if err := c.Mesh.Validate(); err != nil {
			return err
		}
	}
	if c.Projects != nil {
		for _, project := range c.Projects {
			if err := project.Validate(c); err != nil {
				return err
			}
		}
	} else {
		return fmt.Errorf("projects config is required")
	}
	if err := c.validateVirtualFiltersBackend(); err != nil {
		return err
	}
	if c.RateLimiters != nil {
		if err := c.RateLimiters.Validate(); err != nil {
			return err
		}
	}
	if c.ProxyPools != nil {
		for _, pool := range c.ProxyPools {
			if err := pool.Validate(); err != nil {
				return err
			}
		}
	}
	if c.Shared != nil {
		if err := c.Shared.Validate(c); err != nil {
			return err
		}
	}
	return nil
}

func (s *SharedConfig) Validate(c *Config) error {
	if s == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(s.Auth)) {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("shared.auth entry name must not be empty")
		}
		authCfg := s.Auth[name]
		if authCfg == nil {
			return fmt.Errorf("shared.auth['%s'] must not be empty", name)
		}
		if err := authCfg.Validate(); err != nil {
			return fmt.Errorf("shared.auth['%s']: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.NetworkDefaults)) {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("shared.networkDefaults entry name must not be empty")
		}
		ndCfg := s.NetworkDefaults[name]
		if ndCfg == nil {
			return fmt.Errorf("shared.networkDefaults['%s'] must not be empty", name)
		}
		if err := ndCfg.Validate(); err != nil {
			return fmt.Errorf("shared.networkDefaults['%s']: %w", name, err)
		}
		for i, fs := range ndCfg.Failsafe {
			if fs == nil {
				continue
			}
			if err := fs.Validate(); err != nil {
				return fmt.Errorf("shared.networkDefaults['%s'].failsafe[%d]: %w", name, i, err)
			}
		}
		if ndCfg.SelectionPolicy != nil {
			if err := ndCfg.SelectionPolicy.Validate(); err != nil {
				return fmt.Errorf("shared.networkDefaults['%s'].selectionPolicy: %w", name, err)
			}
		}
		if ndCfg.RateLimitBudget != "" && c != nil && !c.HasRateLimiterBudget(ndCfg.RateLimitBudget) {
			return fmt.Errorf("shared.networkDefaults['%s'].rateLimitBudget '%s' does not exist in config.rateLimiters", name, ndCfg.RateLimitBudget)
		}
	}
	return nil
}

func (c *Config) validateVirtualFiltersBackend() error {
	enabled := false
	for _, p := range c.Projects {
		if p == nil {
			continue
		}
		if p.NetworkDefaults != nil && p.NetworkDefaults.Evm != nil && p.NetworkDefaults.Evm.VirtualFilters != nil && p.NetworkDefaults.Evm.VirtualFilters.Enabled {
			enabled = true
			break
		}
		for _, n := range p.Networks {
			if n != nil && n.Evm != nil && n.Evm.VirtualFilters != nil && n.Evm.VirtualFilters.Enabled {
				enabled = true
				break
			}
		}
		if enabled {
			break
		}
	}
	if !enabled {
		return nil
	}
	if c.Database == nil || c.Database.SharedState == nil || c.Database.SharedState.Connector == nil {
		return nil
	}
	driver := c.Database.SharedState.Connector.Driver
	if driver == "" || driver == DriverMemory || driver == DriverRedis {
		return nil
	}
	return fmt.Errorf(
		"evm.virtualFilters requires database.sharedState.connector.driver to be 'memory' or 'redis' (got %q): atomic TTL renewal and lock-fenced CAS are not supported on other backends",
		driver,
	)
}

func (s *ServerConfig) Validate() error {
	if s.ListenV4 != nil {
		if *s.ListenV4 {
			if s.HttpHostV4 == nil {
				return fmt.Errorf("server.listenV4 is true but server.httpHostV4 is not set")
			}
			if s.HttpPortV4 == nil {
				return fmt.Errorf("server.listenV4 is true but server.httpPortV4 is not set")
			}
		}
	}
	if s.ListenV6 != nil {
		if *s.ListenV6 {
			if s.HttpHostV6 == nil {
				return fmt.Errorf("server.listenV6 is true but server.httpHostV6 is not set")
			}
			if s.HttpPortV6 == nil {
				return fmt.Errorf("server.listenV6 is true but server.httpPortV6 is not set")
			}
		}
	}
	if s.MaxTimeout == nil || *s.MaxTimeout == 0 {
		return fmt.Errorf("server.maxTimeout is required")
	}
	if s.MaxRequestBodySize != nil && *s.MaxRequestBodySize < 0 {
		return fmt.Errorf("server.maxRequestBodySize must be 0 (no limit) or greater, got %d", *s.MaxRequestBodySize)
	}
	if ws := s.WebSocket; ws != nil {
		if ws.PingInterval == nil || *ws.PingInterval <= 0 {
			return fmt.Errorf("server.webSocket.pingInterval must be greater than 0")
		}
		if ws.ReadBufferSize < 0 || ws.WriteBufferSize < 0 || ws.MaxMessageSize < 0 {
			return fmt.Errorf("server.webSocket buffer and message sizes must not be negative")
		}
		if ws.MaxSubscriptionsPerConnection < 1 {
			return fmt.Errorf("server.webSocket.maxSubscriptionsPerConnection must be at least 1")
		}
		if ws.MaxConcurrentRequestsPerConnection < 1 {
			return fmt.Errorf("server.webSocket.maxConcurrentRequestsPerConnection must be at least 1")
		}
		if ws.MaxConnections < 0 || ws.MaxConnectionsPerIP < 0 || ws.MaxSubscriptions < 0 {
			return fmt.Errorf("server.webSocket.maxConnections, maxConnectionsPerIP and maxSubscriptions must not be negative")
		}
	}

	// Validate trusted IP forwarders if provided (IPs or CIDRs). Support legacy + new field
	for _, entry := range s.TrustedIPForwarders {
		val := strings.TrimSpace(entry)
		if val == "" {
			return fmt.Errorf("server.trustedForwarders contains empty entry")
		}
		if strings.Contains(val, "/") {
			if _, _, err := net.ParseCIDR(val); err != nil {
				return fmt.Errorf("server.trustedForwarders entry '%s' is not a valid CIDR: %v", val, err)
			}
		} else {
			if ip := net.ParseIP(val); ip == nil {
				return fmt.Errorf("server.trustedForwarders entry '%s' is not a valid IP address", val)
			}
		}
	}
	// No validation for trusted IP headers; treat as raw header names with XFF-like syntax
	return nil
}

func (h *HealthCheckConfig) Validate() error {
	if h.Auth != nil {
		if err := h.Auth.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (a *AdminConfig) Validate() error {
	if a.Auth != nil {
		if err := a.Auth.Validate(); err != nil {
			return err
		}
	}
	if a.CORS != nil {
		if err := a.CORS.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (m *MetricsConfig) Validate() error {
	if m.Enabled != nil && *m.Enabled {
		if !(m.ListenV4 != nil && *m.ListenV4) && !(m.ListenV6 != nil && *m.ListenV6) {
			return fmt.Errorf("metrics.enabled is true but neither metrics.listenV4 nor metrics.listenV6 is true")
		}
		if m.HostV4 == nil && m.HostV6 == nil {
			return fmt.Errorf("metrics.hostV4 or metrics.hostV6 is required when metrics.enabled is true")
		}
		if m.ListenV4 != nil && *m.ListenV4 && m.HostV4 == nil {
			return fmt.Errorf("metrics.listenV4 is true but metrics.hostV4 is not set")
		}
		if m.ListenV6 != nil && *m.ListenV6 && m.HostV6 == nil {
			return fmt.Errorf("metrics.listenV6 is true but metrics.hostV6 is not set")
		}
		if m.Port == nil {
			return fmt.Errorf("metrics.port is required when metrics.enabled is true")
		}
	}

	if m.ErrorLabelMode != "" && m.ErrorLabelMode != ErrorLabelModeVerbose && m.ErrorLabelMode != ErrorLabelModeCompact {
		return fmt.Errorf("metrics.errorLabelMode must be either 'verbose' or 'compact'")
	}

	if m.HistogramBuckets != "" {
		parts := strings.Split(m.HistogramBuckets, ",")
		for _, part := range parts {
			if _, err := strconv.ParseFloat(strings.TrimSpace(part), 64); err != nil {
				return fmt.Errorf("metrics.histogramBuckets contains invalid float value: %s", part)
			}
		}
	}

	// A malformed customization silently keeps or drops the wrong families, so
	// reject it here rather than at Init, where the process is already committed
	// to starting.
	o := m.TelemetryOptions()
	if _, err := telemetry.NewMetricPolicy(o.Customizations, o.LegacyLabels); err != nil {
		return err
	}

	return nil
}

func (r *RateLimiterConfig) Validate() error {
	// Validate store when present
	if r.Store == nil {
		return fmt.Errorf("rateLimiters.store is required")
	}
	switch strings.ToLower(strings.TrimSpace(r.Store.Driver)) {
	case "redis":
		if r.Store.Redis == nil {
			return fmt.Errorf("rateLimiters.store.redis is required when store.type is 'redis'")
		}
		if r.Store.NearLimitRatio != 0 && (r.Store.NearLimitRatio <= 0 || r.Store.NearLimitRatio >= 1) {
			return fmt.Errorf("rateLimiters.store.nearLimitRatio must be > 0 and < 1")
		}
		switch r.Store.OnFailure {
		case "", RateLimitStoreFailureAllow, RateLimitStoreFailureDeny:
			if r.Store.LocalLimitFactor != 0 {
				return fmt.Errorf("rateLimiters.store.localLimitFactor is only used with onFailure: %s", RateLimitStoreFailureLocal)
			}
		case RateLimitStoreFailureLocal:
			if r.Store.LocalLimitFactor <= 0 || r.Store.LocalLimitFactor > 1 {
				return fmt.Errorf("rateLimiters.store.localLimitFactor must be > 0 and <= 1 when onFailure is %s", RateLimitStoreFailureLocal)
			}
		default:
			return fmt.Errorf("rateLimiters.store.onFailure '%s' is invalid, must be one of: %s, %s, %s", r.Store.OnFailure, RateLimitStoreFailureAllow, RateLimitStoreFailureDeny, RateLimitStoreFailureLocal)
		}
		// Validate redis connector
		if err := r.Store.Redis.Validate(); err != nil {
			return fmt.Errorf("rateLimiters.store.redis is invalid: %w", err)
		}
	case "memory":
		if r.Store.OnFailure != "" || r.Store.LocalLimitFactor != 0 {
			return fmt.Errorf("rateLimiters.store.onFailure and localLimitFactor apply only to driver: redis")
		}
	case "":
		fallthrough
	default:
		return fmt.Errorf("rateLimiters.store.type '%s' is invalid must be one of: redis, memory", r.Store.Driver)
	}

	if len(r.Budgets) > 0 {
		for _, budget := range r.Budgets {
			if err := budget.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *RateLimitBudgetConfig) Validate() error {
	hasGetLogsLimits := b.GetLogsMaxAllowedRange > 0 || len(b.GetLogsMaxAllowedRangeByNetwork) > 0
	if len(b.Rules) == 0 && !hasGetLogsLimits {
		return fmt.Errorf("rateLimiter.*.budget.rules is required, add at least one rule")
	}
	for _, rule := range b.Rules {
		if err := rule.Validate(); err != nil {
			return err
		}
	}
	for method, units := range b.CreditUnits {
		if units < 0 {
			return fmt.Errorf("rateLimiter.*.budget.creditUnits.%s must not be negative", method)
		}
	}
	if b.GetLogsMaxAllowedRange < 0 {
		return fmt.Errorf("rateLimiter.*.budget.getLogsMaxAllowedRange must not be negative, got %d", b.GetLogsMaxAllowedRange)
	}
	for pattern, maxRange := range b.GetLogsMaxAllowedRangeByNetwork {
		if strings.TrimSpace(pattern) == "" {
			return fmt.Errorf("rateLimiter.*.budget.getLogsMaxAllowedRangeByNetwork pattern must not be empty")
		}
		if maxRange <= 0 {
			return fmt.Errorf("rateLimiter.*.budget.getLogsMaxAllowedRangeByNetwork.%s must be > 0, got %d", pattern, maxRange)
		}
	}
	return nil
}

// HasCreditRule reports whether any rule in the budget counts credits.
func (b *RateLimitBudgetConfig) HasCreditRule() bool {
	for _, rule := range b.Rules {
		if rule != nil && rule.CountMode == RateLimitCountModeCredit {
			return true
		}
	}
	return false
}

func (r *RateLimitRuleConfig) Validate() error {
	if r.Method == "" {
		return fmt.Errorf("rateLimiter.*.budget.rules.*.method is required")
	}
	// waitTime is deprecated; warn and ignore if provided
	if r.WaitTime != 0 {
		log.Warn().Msg("rateLimiter.*.budget.rules.*.waitTime is deprecated and will be ignored")
	}

	// Period must be one of the supported enums (with legacy duration already mapped in unmarshal)
	switch r.Period {
	case RateLimitPeriodSecond, RateLimitPeriodMinute, RateLimitPeriodHour, RateLimitPeriodDay,
		RateLimitPeriodWeek, RateLimitPeriodMonth, RateLimitPeriodYear:
		// ok
	default:
		return fmt.Errorf("rateLimiter.*.budget.rules.*.period must be one of: second, minute, hour, day, week, month, year")
	}

	switch r.CountMode {
	case "", RateLimitCountModeRequest, RateLimitCountModeCredit:
		// ok
	default:
		return fmt.Errorf("rateLimiter.*.budget.rules.*.countMode '%s' is invalid, must be one of: %s, %s", r.CountMode, RateLimitCountModeRequest, RateLimitCountModeCredit)
	}

	// A zero ceiling would reject every request with a non-zero cost.
	if r.CountMode == RateLimitCountModeCredit && r.MaxCount == 0 {
		return fmt.Errorf("rateLimiter.*.budget.rules.*.maxCount must be greater than 0 when countMode is %s", RateLimitCountModeCredit)
	}
	return nil
}

func (p *ProxyPoolConfig) Validate() error {
	if p.ID == "" {
		return fmt.Errorf("proxyPool.*.id is required under proxyPools")
	}
	if len(p.Urls) == 0 {
		return fmt.Errorf("proxyPool.*.urls is required under proxyPool.*.id '%s', add at least one URL", p.ID)
	}

	for _, url := range p.Urls {
		urlLower := strings.ToLower(url)
		if !strings.HasPrefix(urlLower, "http://") &&
			!strings.HasPrefix(urlLower, "https://") &&
			!strings.HasPrefix(urlLower, "socks5://") {
			return fmt.Errorf("proxyPool.*.urls under proxyPool.*.id '%s' must be valid HTTP, HTTPS, or SOCKS5 URLs, got: %s", p.ID, url)
		}
	}
	return nil
}

func (d *DatabaseConfig) Validate() error {
	if d.EvmJsonRpcCache != nil {
		if err := d.EvmJsonRpcCache.Validate(); err != nil {
			return err
		}
	}
	// SVM reuses the same CacheConfig/CachePolicyConfig types as EVM, so it gets
	// the identical connector-uniqueness, connector-reference, item-size, TTL and
	// appliesTo checks simply by being wired in here. Before this, a malformed
	// svmJsonRpcCache block sailed through startup and only failed later inside
	// svm.NewSvmJsonRpcCache — which erpc/init.go downgrades to a warning, so the
	// cache silently did not exist.
	if d.SvmJsonRpcCache != nil {
		if err := d.SvmJsonRpcCache.Validate(); err != nil {
			return err
		}
	}
	if d.SharedState != nil {
		if err := d.SharedState.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (s *SharedStateConfig) Validate() error {
	if s.Connector != nil {
		if err := s.Connector.Validate(); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("sharedState.connector is required")
	}
	if s.FallbackTimeout == 0 {
		return fmt.Errorf("sharedState.fallbackTimeout is required")
	}
	if s.FallbackTimeout.Duration() < 100*time.Millisecond {
		return fmt.Errorf("sharedState.fallbackTimeout should be at least 100ms")
	}
	if s.LockTtl == 0 {
		return fmt.Errorf("sharedState.lockTtl is required")
	}
	if s.LockTtl.Duration() < 1*time.Second {
		return fmt.Errorf("sharedState.lockTtl should be at least 1s")
	}

	// Validate timeout relationships for the best-effort design
	fallbackTimeout := s.FallbackTimeout.Duration()
	lockTtl := s.LockTtl.Duration()
	lockMaxWait := s.LockMaxWait.Duration()
	updateMaxWait := s.UpdateMaxWait.Duration()

	// LockTtl should be long enough to complete remote operations (get + set)
	// It should be at least as long as FallbackTimeout to allow one remote operation
	if lockTtl < fallbackTimeout {
		return fmt.Errorf("sharedState.lockTtl (%v) should be at least as long as fallbackTimeout (%v) to complete remote operations",
			lockTtl, fallbackTimeout)
	}

	// A held lock delays the counter's next publish by up to lockMaxWait
	if lockMaxWait >= fallbackTimeout {
		return fmt.Errorf("sharedState.lockMaxWait (%v) should be less than fallbackTimeout (%v): it is how long a counter push waits for a lock another instance holds, delaying the next publish",
			lockMaxWait, fallbackTimeout)
	}

	if updateMaxWait >= fallbackTimeout {
		return fmt.Errorf("sharedState.updateMaxWait (%v) should be less than fallbackTimeout (%v) as it's a foreground latency budget",
			updateMaxWait, fallbackTimeout)
	}

	if s.HeadMesh != nil {
		if err := s.HeadMesh.Validate(); err != nil {
			return err
		}
	}

	return nil
}

func (h *HeadMeshConfig) Validate() error {
	if h == nil || !h.IsEnabled() {
		return nil
	}
	if h.LeaseTtl.Duration() < 2*time.Second {
		return fmt.Errorf("sharedState.headMesh.leaseTtl (%v) should be at least 2s", h.LeaseTtl.Duration())
	}
	if h.FallbackAfter.Duration() < 500*time.Millisecond {
		return fmt.Errorf("sharedState.headMesh.fallbackAfter (%v) should be at least 500ms", h.FallbackAfter.Duration())
	}
	return nil
}

func (c *CacheConfig) Validate() error {
	switch c.CachingStrategy {
	case "", CachingStrategyDefaultAllow, CachingStrategyDefaultIgnore:
		// empty is fine pre-SetDefaults; after SetDefaults it is defaultAllow
	default:
		return fmt.Errorf("cache.*.cachingStrategy must be 'defaultAllow' or 'defaultIgnore', got %q", c.CachingStrategy)
	}
	existingIds := make(map[string]bool)
	for _, connector := range c.Connectors {
		if err := connector.Validate(); err != nil {
			return err
		}
		if existingIds[connector.Id] {
			return fmt.Errorf("cache.*.connectors.*.id must be unique, '%s' is duplicated", connector.Id)
		}
		existingIds[connector.Id] = true
	}
	for _, policy := range c.Policies {
		if err := policy.Validate(c); err != nil {
			return err
		}
	}
	if c.Compression != nil {
		if err := c.Compression.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (c *CompressionConfig) Validate() error {
	if c.Algorithm != "" && c.Algorithm != "zstd" {
		return fmt.Errorf("cache.*.compression.algorithm must be 'zstd' (currently the only supported algorithm)")
	}

	if c.ZstdLevel != "" {
		validLevels := []string{"fastest", "default", "better", "best"}
		found := false
		for _, level := range validLevels {
			if c.ZstdLevel == level {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("cache.*.compression.zstdLevel must be one of: fastest, default, better, best")
		}
	}

	if c.Threshold < 0 {
		return fmt.Errorf("cache.*.compression.threshold must be greater than or equal to 0")
	}

	return nil
}

func (p *CachePolicyConfig) Validate(c *CacheConfig) error {
	if p.Network == "" {
		return fmt.Errorf("cache.*.policies.*.network is required")
	}
	if p.Method == "" {
		return fmt.Errorf("cache.*.policies.*.method is required")
	}
	if p.Connector == "" {
		return fmt.Errorf("cache.*.policies.*.connector is required")
	}

	found := false
	for _, connector := range c.Connectors {
		if connector.Id == p.Connector {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("cache.*.policies.*.connector '%s' does not exist in cache.connectors", p.Connector)
	}

	if p.MinItemSize != nil {
		if _, err := util.ParseByteSize(*p.MinItemSize); err != nil {
			return fmt.Errorf("cache.*.policies.*.minItemSize is invalid: %w", err)
		}
	}

	if p.MaxItemSize != nil {
		if _, err := util.ParseByteSize(*p.MaxItemSize); err != nil {
			return fmt.Errorf("cache.*.policies.*.maxItemSize is invalid: %w", err)
		}
	}

	if p.MinItemSize != nil && p.MaxItemSize != nil {
		minSize, _ := util.ParseByteSize(*p.MinItemSize)
		maxSize, _ := util.ParseByteSize(*p.MaxItemSize)
		if minSize > maxSize {
			return fmt.Errorf("cache.*.policies.*.minItemSize must be less than or equal to maxItemSize")
		}
	}

	// Validate appliesTo
	switch p.AppliesTo {
	case "", CachePolicyAppliesToBoth, CachePolicyAppliesToGet, CachePolicyAppliesToSet:
		// ok (empty will be defaulted to both by SetDefaults)
	default:
		return fmt.Errorf("cache.*.policies.*.appliesTo must be one of: get, set, both")
	}

	if p.TTL != nil {
		if err := p.TTL.validate("cache.*.policies.*.ttl"); err != nil {
			return err
		}
		// Block-time-derived TTLs describe head freshness; other finality
		// states are immutable and must not silently pick up a dynamic TTL.
		if p.TTL.BlockTimeMultiplier > 0 && p.Finality != DataFinalityStateRealtime {
			return fmt.Errorf("cache.*.policies.*.ttl.blockTimeMultiplier is only supported when finality is 'realtime'")
		}
	}

	return nil
}

func (c *ConnectorConfig) Validate() error {
	if c.Id == "" {
		return fmt.Errorf("*.connector.id is required")
	}
	if c.Driver == "" {
		return fmt.Errorf("database.*.connector.driver is required")
	}
	drivers := []ConnectorDriverType{DriverMemory, DriverRedis, DriverPostgreSQL, DriverDynamoDB, DriverGrpc}
	if !slices.Contains(drivers, c.Driver) {
		return fmt.Errorf("database.*.connector.driver '%s' is invalid must be one of: %v", c.Driver, drivers)
	}
	if c.Driver == DriverMemory && c.Memory == nil {
		return fmt.Errorf("database.*.connector.memory is required when driver is memory")
	}
	if c.Driver == DriverRedis && c.Redis == nil {
		return fmt.Errorf("database.*.connector.redis is required when driver is redis")
	}
	if c.Driver == DriverPostgreSQL && c.PostgreSQL == nil {
		return fmt.Errorf("database.*.connector.postgresql is required when driver is postgresql")
	}
	if c.Driver == DriverDynamoDB && c.DynamoDB == nil {
		return fmt.Errorf("database.*.connector.dynamodb is required when driver is dynamodb")
	}

	// TODO switch to go-validator library :D
	if c.Memory != nil && (c.Redis != nil || c.PostgreSQL != nil || c.DynamoDB != nil) {
		return fmt.Errorf("database.*.connector.memory is mutually exclusive with database.*.connector.redis, database.*.connector.postgresql, and database.*.connector.dynamodb")
	}
	if c.Redis != nil && (c.Memory != nil || c.PostgreSQL != nil || c.DynamoDB != nil) {
		return fmt.Errorf("database.*.connector.redis is mutually exclusive with database.*.connector.memory, database.*.connector.postgresql, and database.*.connector.dynamodb")
	}
	if c.PostgreSQL != nil && (c.Memory != nil || c.Redis != nil || c.DynamoDB != nil) {
		return fmt.Errorf("database.*.connector.postgresql is mutually exclusive with database.*.connector.memory, database.*.connector.redis, and database.*.connector.dynamodb")
	}
	if c.DynamoDB != nil && (c.Memory != nil || c.Redis != nil || c.PostgreSQL != nil) {
		return fmt.Errorf("database.*.connector.dynamodb is mutually exclusive with database.*.connector.memory, database.*.connector.redis, and database.*.connector.postgresql")
	}

	if c.DynamoDB != nil {
		if err := c.DynamoDB.Validate(); err != nil {
			return err
		}
	}
	if c.PostgreSQL != nil {
		if err := c.PostgreSQL.Validate(); err != nil {
			return err
		}
	}
	if c.Redis != nil {
		if err := c.Redis.Validate(); err != nil {
			return err
		}
	}
	if c.Memory != nil {
		if err := c.Memory.Validate(); err != nil {
			return err
		}
	}
	if c.Grpc != nil {
		if err := c.Grpc.Validate(); err != nil {
			return err
		}
	}

	for i, fsCfg := range c.FailsafeForGets {
		if err := validateConnectorFailsafe(c.Id, "failsafeForGets", i, fsCfg); err != nil {
			return err
		}
	}
	for i, fsCfg := range c.FailsafeForSets {
		if err := validateConnectorFailsafe(c.Id, "failsafeForSets", i, fsCfg); err != nil {
			return err
		}
	}

	return nil
}

// MaxGrpcConnPoolSize is the upper bound accepted for a gRPC connection-pool
// size. It guards against a fat-fingered value opening an absurd number of
// connections to each backing server; it is not a recommended operating point.
const MaxGrpcConnPoolSize = 256

func validateGrpcConnPoolSize(scope string, poolSize int) error {
	if poolSize < 0 {
		return fmt.Errorf("%s.poolSize must not be negative", scope)
	}
	if poolSize > MaxGrpcConnPoolSize {
		return fmt.Errorf("%s.poolSize must be <= %d", scope, MaxGrpcConnPoolSize)
	}
	return nil
}

// validateGrpcHealthCheckMount rejects a health check on an endpoint mounted
// below a URL path. grpc-go opens the health Watch stream past every
// interceptor, so it always calls bare `/grpc.health.v1.Health/Watch`, never
// the mount; the answer would come from whatever serves the root.
func validateGrpcHealthCheckMount(scope, endpoint, healthCheckService string) error {
	if healthCheckService == "" {
		return nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("%s: invalid gRPC endpoint %s: %w", scope, util.RedactEndpoint(endpoint), err)
	}
	if strings.TrimRight(parsed.Path, "/") != "" {
		return fmt.Errorf("%s.healthCheckService cannot be used with %s: the URL path mounts every call, but the gRPC health check always calls the root path", scope, util.RedactEndpoint(endpoint))
	}
	return nil
}

// validateGrpcMetadataHeaders rejects keys or values that grpc-go refuses at
// send time (empty, uppercase, pseudo-header, invalid token bytes, or
// non-printable ASCII on non-binary values), failing at config load instead of
// turning every cache Get() into a client-side error.
func validateGrpcMetadataHeaders(scope string, headers map[string]string) error {
	for k, v := range headers {
		if k == "" {
			return fmt.Errorf("%s contains an empty header key", scope)
		}
		if k[0] == ':' {
			return fmt.Errorf("%s key %q must not start with ':'", scope, k)
		}
		for i := 0; i < len(k); i++ {
			b := k[i]
			valid := (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '.' || b == '_' || b == '-'
			if !valid {
				return fmt.Errorf("%s key %q must contain only lowercase ASCII letters, digits, '.', '_', or '-'", scope, k)
			}
		}
		if !strings.HasSuffix(k, "-bin") {
			for i := 0; i < len(v); i++ {
				if v[i] < 0x20 || v[i] > 0x7E {
					return fmt.Errorf("%s value for key %q must contain only printable ASCII characters", scope, k)
				}
			}
		}
	}
	return nil
}

// Validate checks the gRPC cache-connector knobs. A zero PoolSize is valid and
// means "use the built-in default".
func (g *GrpcConnectorConfig) Validate() error {
	if err := validateGrpcConnPoolSize("database.*.connector.grpc", g.PoolSize); err != nil {
		return err
	}
	for _, server := range g.Servers {
		if err := validateGrpcHealthCheckMount("database.*.connector.grpc", server, g.HealthCheckService); err != nil {
			return err
		}
	}
	if err := validateGrpcMetadataHeaders("database.*.connector.grpc.getHeaders", g.GetHeaders); err != nil {
		return err
	}
	return nil
}

// Validate checks the gRPC upstream knobs. A zero PoolSize is valid and means
// "use the built-in default".
func (g *GrpcUpstreamConfig) Validate(endpoint string) error {
	if err := validateGrpcConnPoolSize("upstream.*.grpc", g.PoolSize); err != nil {
		return err
	}
	return validateGrpcHealthCheckMount("upstream.*.grpc", endpoint, g.HealthCheckService)
}

func validateConnectorFailsafe(connectorId, field string, index int, fsCfg *FailsafeConfig) error {
	if fsCfg == nil {
		return nil
	}
	prefix := fmt.Sprintf("connector '%s'.%s[%d]", connectorId, field, index)
	if fsCfg.Consensus != nil {
		return fmt.Errorf("%s: consensus is not supported for connector-level failsafe", prefix)
	}
	if len(fsCfg.MatchCommitment) > 0 {
		return fmt.Errorf("%s: matchCommitment is not supported for connector-level failsafe", prefix)
	}
	return nil
}

func (p *DynamoDBConnectorConfig) Validate() error {
	if p.Table == "" {
		return fmt.Errorf("database.*.connector.dynamodb.table is required")
	}
	if p.PartitionKeyName == "" {
		return fmt.Errorf("database.*.connector.dynamodb.partitionKeyName is required")
	}
	if p.RangeKeyName == "" {
		return fmt.Errorf("database.*.connector.dynamodb.rangeKeyName is required")
	}
	if p.ReverseIndexName == "" {
		return fmt.Errorf("database.*.connector.dynamodb.reverseIndexName is required")
	}
	if p.TTLAttributeName == "" {
		return fmt.Errorf("database.*.connector.dynamodb.ttlAttributeName is required")
	}
	if p.InitTimeout == 0 {
		return fmt.Errorf("database.*.connector.dynamodb.initTimeout is required")
	}
	if p.GetTimeout == 0 {
		return fmt.Errorf("database.*.connector.dynamodb.getTimeout is required")
	}
	if p.SetTimeout == 0 {
		return fmt.Errorf("database.*.connector.dynamodb.setTimeout is required")
	}
	if p.StatePollInterval == 0 {
		return fmt.Errorf("database.*.connector.dynamodb.statePollInterval is required")
	}
	return nil
}

func (p *PostgreSQLConnectorConfig) Validate() error {
	if p.ConnectionUri == "" {
		return fmt.Errorf("database.*.connector.postgresql.connectionUri is required")
	}
	if p.Table == "" {
		return fmt.Errorf("database.*.connector.postgresql.table is required")
	}
	if p.MinConns == 0 {
		return fmt.Errorf("database.*.connector.postgresql.minConns is required")
	}
	if p.MaxConns == 0 {
		return fmt.Errorf("database.*.connector.postgresql.maxConns is required")
	}
	if p.InitTimeout == 0 {
		return fmt.Errorf("database.*.connector.postgresql.initTimeout is required")
	}
	if p.GetTimeout == 0 {
		return fmt.Errorf("database.*.connector.postgresql.getTimeout is required")
	}
	if p.SetTimeout == 0 {
		return fmt.Errorf("database.*.connector.postgresql.setTimeout is required")
	}

	if p.IAMAuth != nil && p.IAMAuth.Enabled {
		if p.IAMAuth.Endpoint == "" {
			return fmt.Errorf("postgresql.iamAuth.endpoint could not be derived from connectionUri; set it explicitly as host:port")
		}
		if !strings.Contains(p.IAMAuth.Endpoint, ":") {
			return fmt.Errorf("postgresql.iamAuth.endpoint must include a port (host:port)")
		}
		if p.IAMAuth.DBUser == "" {
			return fmt.Errorf("postgresql.iamAuth.dbUser could not be derived from connectionUri; set it explicitly or include a user in connectionUri")
		}
		if parsed, err := url.Parse(p.ConnectionUri); err == nil {
			// Reject static password alongside IAM auth.
			if parsed.User != nil {
				if pw, hasPw := parsed.User.Password(); hasPw && pw != "" {
					return fmt.Errorf("postgresql.iamAuth: cannot combine IAM auth with a static password in connectionUri (got password for user %q)", parsed.User.Username())
				}
			}
			// Reject dbUser that disagrees with the URI user — rdsutils signs for
			// DBUser while pgx connects as the URI user, causing a silent auth mismatch.
			if parsed.User != nil {
				if uriUser := parsed.User.Username(); uriUser != "" && p.IAMAuth.DBUser != uriUser {
					return fmt.Errorf("postgresql.iamAuth.dbUser %q does not match the user in connectionUri %q; they must be identical", p.IAMAuth.DBUser, uriUser)
				}
			}
			// Require a TLS-enforcing sslmode; checking for sslmode= presence alone
			// would let sslmode=disable through.
			sslmode := parsed.Query().Get("sslmode")
			if !slices.Contains([]string{"require", "verify-ca", "verify-full"}, sslmode) {
				return fmt.Errorf("postgresql.iamAuth requires SSL; sslmode must be require, verify-ca, or verify-full (got %q; SetDefaults appends sslmode=require automatically)", sslmode)
			}
		}
		if p.IAMAuth.Auth != nil {
			if !slices.Contains([]string{"file", "env", "secret"}, p.IAMAuth.Auth.Mode) {
				return fmt.Errorf("postgresql.iamAuth.auth.mode %q is invalid; must be file, env, or secret", p.IAMAuth.Auth.Mode)
			}
		}
	}

	return nil
}

func (c *RedisConnectorConfig) Validate() error {
	uri := strings.TrimSpace(c.URI)
	if uri == "" {
		return fmt.Errorf("database.*.connector.redis.uri is required")
	}

	// Enforce supported schemes.
	if !strings.HasPrefix(uri, "rediss://") && !strings.HasPrefix(uri, "redis://") {
		return fmt.Errorf("redis connector: invalid URI scheme, must be 'rediss://' or 'redis://'")
	}

	if c.IAMAuth != nil && c.IAMAuth.Enabled {
		if c.IAMAuth.CacheName == "" {
			return fmt.Errorf("redis.iamAuth.cacheName is required when iamAuth.enabled is true")
		}
		if c.IAMAuth.UserID == "" {
			return fmt.Errorf("redis.iamAuth.userID is required when iamAuth.enabled is true")
		}
		// IAM auth requires TLS; SetDefaults promotes addr to rediss:// automatically.
		if !strings.HasPrefix(uri, "rediss://") {
			return fmt.Errorf("redis.iamAuth requires in-transit TLS: URI must use 'rediss://' scheme (set tls.enabled: true with addr, or use a rediss:// URI)")
		}
		// Reject static password alongside IAM auth.
		if parsed, perr := url.Parse(uri); perr == nil && parsed.User != nil {
			if pw, hasPw := parsed.User.Password(); hasPw && pw != "" {
				return fmt.Errorf("redis.iamAuth: cannot combine IAM auth with a static password (got password for user %q)", parsed.User.Username())
			}
		}
		if c.IAMAuth.Auth != nil {
			if !slices.Contains([]string{"file", "env", "secret"}, c.IAMAuth.Auth.Mode) {
				return fmt.Errorf("redis.iamAuth.auth.mode %q is invalid; must be file, env, or secret", c.IAMAuth.Auth.Mode)
			}
		}
	}

	// Validate lock retry interval
	if c.LockRetryInterval.Duration() < 100*time.Millisecond && c.LockRetryInterval.Duration() > 0 {
		return fmt.Errorf("redis.lockRetryInterval should be at least 100ms to avoid excessive Redis load")
	}

	return nil
}

func (p *MemoryConnectorConfig) Validate() error {
	return nil
}

func (p *ProjectConfig) Validate(c *Config) error {
	if p.Id == "" {
		return fmt.Errorf("project id is required")
	}
	if p.AuthRef != "" {
		return fmt.Errorf("project '%s': unresolved authRef '%s' (call ResolveSharedRefs or SetDefaults before Validate)", p.Id, p.AuthRef)
	}
	if p.NetworkDefaultsRef != "" {
		return fmt.Errorf("project '%s': unresolved networkDefaultsRef '%s' (call ResolveSharedRefs or SetDefaults before Validate)", p.Id, p.NetworkDefaultsRef)
	}
	if len(p.Providers) > 0 {
		existingIds := make(map[string]bool)
		for _, provider := range p.Providers {
			if err := provider.Validate(c); err != nil {
				return err
			}
			if existingIds[provider.Id] {
				return fmt.Errorf("project.*.providers.*.id must be unique, '%s' is duplicated", provider.Id)
			}
			existingIds[provider.Id] = true
		}
	}
	if len(p.Upstreams) > 0 {
		existingIds := make(map[string]bool)
		for _, upstream := range p.Upstreams {
			if err := upstream.Validate(c, false); err != nil {
				return err
			}
			if existingIds[upstream.Id] {
				return fmt.Errorf("project.*.upstreams.*.id must be unique, '%s' is duplicated", upstream.Id)
			}
			existingIds[upstream.Id] = true
		}
	} else if len(p.Providers) == 0 {
		return fmt.Errorf("project.*.upstreams or project.*.providers is required, add at least one of them")
	}
	// Provider-generated upstreams copy upstreamDefaults only when no override
	// matches, and that copy runs in a background bootstrap task. The
	// executor's rejection is then only a log line and the upstream drops out.
	if p.UpstreamDefaults != nil {
		for _, fs := range p.UpstreamDefaults.Failsafe {
			if fs != nil && fs.Consensus != nil {
				return fmt.Errorf("project.*.upstreamDefaults: failsafe.consensus is only supported for network-level failsafe")
			}
			if fs != nil && len(fs.MatchCommitment) > 0 {
				return fmt.Errorf("project.*.upstreamDefaults: failsafe.matchCommitment is only supported for network-level failsafe")
			}
		}
		if p.UpstreamDefaults.Evm != nil && p.UpstreamDefaults.Evm.FinalizedPollerDebounce.Duration() < 0 {
			return fmt.Errorf("project.*.upstreamDefaults.evm.finalizedPollerDebounce must be greater than or equal to 0")
		}
	}
	if p.NetworkDefaults != nil {
		if err := p.NetworkDefaults.Validate(); err != nil {
			return err
		}
	}
	// Before the networks: each network's block already carries the project's
	// folded in, so a project error must be reported as the project's.
	if err := p.Integrity.Validate(); err != nil {
		return fmt.Errorf("project.*: %w", err)
	}
	if p.Networks != nil {
		existingIds := make(map[string]bool)
		existingAliases := make(map[string]bool)
		for _, network := range p.Networks {
			if err := network.Validate(c); err != nil {
				return err
			}
			ntwId := network.NetworkId()
			if existingIds[ntwId] {
				return fmt.Errorf("project.*.networks.*.id must be unique, '%s' is duplicated", ntwId)
			}
			existingIds[ntwId] = true
			if network.Alias != "" {
				if existingAliases[network.Alias] {
					return fmt.Errorf("project.*.networks.*.alias must be unique, '%s' is duplicated", network.Alias)
				}
				existingAliases[network.Alias] = true
			}
		}
	}
	// Cross-object: both lists are validated individually above; this catches the
	// pair that is individually legal but jointly useless.
	if err := validateSvmUpstreamNetworkPairing(p.Upstreams, p.Networks); err != nil {
		return err
	}
	if p.Auth != nil {
		if err := p.Auth.Validate(); err != nil {
			return err
		}
	}
	if p.CORS != nil {
		if err := p.CORS.Validate(); err != nil {
			return err
		}
	}
	if p.AllowClientDirectives != nil && *p.AllowClientDirectives != "" {
		if _, err := NewWildcardMatcher(*p.AllowClientDirectives); err != nil {
			return fmt.Errorf("project.*.allowClientDirectives pattern is invalid: %w", err)
		}
	}
	if p.RateLimitBudget != "" {
		if !c.HasRateLimiterBudget(p.RateLimitBudget) {
			return fmt.Errorf("project.*.rateLimitBudget '%s' does not exist in config.rateLimiters", p.RateLimitBudget)
		}
	}
	return nil
}

func (a *AuthConfig) Validate() error {
	if len(a.Strategies) == 0 {
		return fmt.Errorf("project.*.auth.strategies is required, add at least one strategy")
	}

	// Track database connector IDs to ensure uniqueness
	databaseConnectorIds := make(map[string]bool)

	for _, strategy := range a.Strategies {
		if err := strategy.Validate(); err != nil {
			return err
		}

		// Validate unique connector IDs for database strategies
		if strategy.Type == AuthTypeDatabase && strategy.Database != nil && strategy.Database.Connector != nil {
			connectorId := strategy.Database.Connector.Id
			if connectorId != "" {
				if databaseConnectorIds[connectorId] {
					return fmt.Errorf("database auth strategy connector ID '%s' is not unique, each database strategy must have a unique connector ID", connectorId)
				}
				databaseConnectorIds[connectorId] = true
			}
		}
	}
	return nil
}

func (s *AuthStrategyConfig) Validate() error {
	if s.Type == "" {
		return fmt.Errorf("auth.*.type is required")
	}
	if s.AllowClientDirectives != nil && *s.AllowClientDirectives != "" {
		if _, err := NewWildcardMatcher(*s.AllowClientDirectives); err != nil {
			return fmt.Errorf("auth.*.allowClientDirectives pattern is invalid: %w", err)
		}
	}
	switch s.Type {
	case AuthTypeNetwork:
		if s.Network == nil {
			return fmt.Errorf("auth.*.network is required for network strategy")
		}
		if err := s.Network.Validate(); err != nil {
			return err
		}
	case AuthTypeSecret:
		if s.Secret == nil {
			return fmt.Errorf("auth.*.secret is required for secret strategy")
		}
		if err := s.Secret.Validate(); err != nil {
			return err
		}
	case AuthTypeJwt:
		if s.Jwt == nil {
			return fmt.Errorf("auth.*.jwt is required for jwt strategy")
		}
		if err := s.Jwt.Validate(); err != nil {
			return err
		}
	case AuthTypeSiwe:
		if s.Siwe == nil {
			return fmt.Errorf("auth.*.siwe is required for siwe strategy")
		}
		if err := s.Siwe.Validate(); err != nil {
			return err
		}
	case AuthTypeDatabase:
		if s.Database == nil {
			return fmt.Errorf("auth.*.database is required for database strategy")
		}
		if err := s.Database.Validate(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("auth.*.type '%s' is invalid must be one of: %v", s.Type, []AuthType{
			AuthTypeNetwork,
			AuthTypeSecret,
			AuthTypeJwt,
			AuthTypeSiwe,
			AuthTypeDatabase,
		})
	}
	return nil
}

func (s *DatabaseStrategyConfig) Validate() error {
	if s.Connector == nil {
		return fmt.Errorf("auth.*.database.connector is required")
	}

	if s.Cache != nil {
		if s.Cache.TTL != nil && *s.Cache.TTL < 0 {
			return fmt.Errorf("auth.*.database.cache.ttl must be non-negative")
		}
		if s.Cache.MaxSize != nil && *s.Cache.MaxSize <= 0 {
			return fmt.Errorf("auth.*.database.cache.maxSize must be positive")
		}
		if s.Cache.MaxCost != nil && *s.Cache.MaxCost <= 0 {
			return fmt.Errorf("auth.*.database.cache.maxCost must be positive")
		}
		if s.Cache.NumCounters != nil && *s.Cache.NumCounters <= 0 {
			return fmt.Errorf("auth.*.database.cache.numCounters must be positive")
		}
	}

	return s.Connector.Validate()
}

func (s *NetworkStrategyConfig) Validate() error {
	return nil
}

func (s *SecretStrategyConfig) Validate() error {
	if s.Value == "" {
		return fmt.Errorf("auth.*.secret.value is required")
	}
	return nil
}

func (j *JwtStrategyConfig) Validate() error {
	jwksURL := strings.TrimSpace(j.VerificationJwksUrl)
	if len(j.VerificationKeys) == 0 && jwksURL == "" {
		return fmt.Errorf("auth.*.jwt.verificationKeys or auth.*.jwt.verificationJwksUrl is required")
	}
	if jwksURL != "" {
		parsed, err := url.Parse(jwksURL)
		// Prefer Hostname() over Host: values like "https://:443/jwks" parse with
		// Host=":443" but an empty hostname, which cannot be fetched.
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
			return fmt.Errorf("auth.*.jwt.verificationJwksUrl must be a valid HTTP or HTTPS URL, got: %s", j.VerificationJwksUrl)
		}
	}
	for claim, values := range j.ClaimMatchers {
		if len(values) == 0 {
			return fmt.Errorf("auth.*.jwt.claimMatchers.%s: must not be empty", claim)
		}
		for _, v := range values {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("auth.*.jwt.claimMatchers.%s: empty value not allowed", claim)
			}
		}
	}
	return nil
}

func (s *SiweStrategyConfig) Validate() error {
	return nil
}

func (c *CORSConfig) Validate() error {
	if len(c.AllowedOrigins) == 0 {
		return fmt.Errorf("*.cors.allowedOrigins is required, add at least one allowed origin")
	}
	return nil
}

func (u *ProviderConfig) Validate(c *Config) error {
	if u.Id == "" {
		return fmt.Errorf("project.*.providers.*.id is required")
	}
	if u.Vendor == "" {
		return fmt.Errorf("project.*.providers.*.vendor is required")
	}
	if u.UpstreamIdTemplate == "" {
		return fmt.Errorf("project.*.providers.*.upstreamIdTemplate is required")
	}
	if u.OnlyNetworks != nil && u.IgnoreNetworks != nil {
		return fmt.Errorf("project.*.providers.*.onlyNetworks and project.*.providers.*.ignoreNetworks are mutually exclusive")
	}
	if u.Overrides != nil {
		for _, override := range u.Overrides {
			if err := override.Validate(c, true); err != nil {
				return err
			}
		}
	}
	if u.OnlyNetworks != nil {
		for _, network := range u.OnlyNetworks {
			if !IsValidNetwork(network) {
				return fmt.Errorf("project.*.providers.*.onlyNetworks.* '%s' is invalid must be like evm:1", network)
			}
		}
	}
	if u.IgnoreNetworks != nil {
		for _, network := range u.IgnoreNetworks {
			if !IsValidNetwork(network) {
				return fmt.Errorf("project.*.providers.*.ignoreNetworks.* '%s' is invalid must be like evm:1", network)
			}
		}
	}
	return nil
}

func (u *UpstreamConfig) Validate(c *Config, skipEndpointCheck bool) error {
	if !skipEndpointCheck && u.Endpoint == "" {
		return fmt.Errorf("upstream.*.endpoint is required")
	}
	// routing.probe is compared by value against the two constants, so an
	// unrecognised spelling — a YAML boolean such as `probe: false` lands here
	// as the string "false" — silently means "not off", i.e. probing stays on
	// while the config reads as though it were disabled.
	if u.Routing != nil && u.Routing.Probe != "" {
		allowed := []ProbeMode{ProbeModeOn, ProbeModeOff}
		if !slices.Contains(allowed, u.Routing.Probe) {
			return fmt.Errorf("upstream '%s': routing.probe '%s' is invalid, must be one of: %v",
				u.Id, u.Routing.Probe, allowed)
		}
	}
	if ca := u.CreditAllowance; ca != nil && (ca.Credits <= 0 || ca.ApiKey == "") {
		return fmt.Errorf("upstream '%s': creditAllowance needs credits > 0 and apiKey", u.Id)
	}
	if u.Evm != nil {
		if err := u.Evm.Validate(u); err != nil {
			return err
		}
	}
	if u.Svm != nil {
		if err := u.Svm.Validate(u); err != nil {
			return err
		}
	}
	if u.Failsafe != nil {
		for _, fs := range u.Failsafe {
			if err := fs.Validate(); err != nil {
				return err
			}
			if len(fs.MatchCommitment) > 0 {
				return fmt.Errorf("upstream '%s': failsafe.matchCommitment is only supported for network-level failsafe", u.Id)
			}
			// Upstreams register in the background, so the executor's own
			// rejection only logs and erpc keeps serving without the upstream.
			if fs.Consensus != nil {
				return fmt.Errorf("upstream '%s': failsafe.consensus is only supported for network-level failsafe", u.Id)
			}
		}
	}
	if u.JsonRpc != nil {
		if err := u.JsonRpc.Validate(c); err != nil {
			return err
		}
	}
	if u.Grpc != nil {
		if err := u.Grpc.Validate(u.Endpoint); err != nil {
			return err
		}
	}
	if u.RateLimitAutoTune != nil {
		if err := u.RateLimitAutoTune.Validate(); err != nil {
			return err
		}
	}
	switch u.RateLimitCountMode {
	case "", RateLimitCountModeRequest, RateLimitCountModeCredit:
	default:
		return fmt.Errorf("upstream.*.rateLimitCountMode '%s' is invalid, must be one of: %s, %s", u.RateLimitCountMode, RateLimitCountModeRequest, RateLimitCountModeCredit)
	}
	if u.RateLimitBudget != "" {
		budget := c.RateLimiterBudget(u.RateLimitBudget)
		if budget == nil {
			return fmt.Errorf("upstream.*.rateLimitBudget '%s' does not exist in config.rateLimiters", u.RateLimitBudget)
		}
		// Two cost sources for one counter; reject rather than pick silently.
		if u.RateLimitCountMode == RateLimitCountModeCredit {
			if len(budget.CreditUnits) > 0 {
				return fmt.Errorf("upstream.*.rateLimitCountMode is '%s' but its budget '%s' also defines creditUnits; an upstream prices calls from its vendor's table, so remove one of them", RateLimitCountModeCredit, budget.Id)
			}
			if budget.HasCreditRule() {
				return fmt.Errorf("upstream.*.rateLimitCountMode is '%s' but its budget '%s' also sets rules.*.countMode; set it in one place only", RateLimitCountModeCredit, budget.Id)
			}
		}
	}
	return nil
}

func (e *EvmUpstreamConfig) Validate(u *UpstreamConfig) error {
	if !util.IsNativeProtocol(u.Endpoint) {
		if e.ChainId > 0 {
			return fmt.Errorf("upstream.*.evm.chainId must be 0 for non-http endpoints, but '%d' is provided for %s", e.ChainId, util.RedactEndpoint(u.Endpoint))
		}
	}
	switch e.SubscriptionSource {
	case "", SubscriptionSourceOff, SubscriptionSourceOnDemand, SubscriptionSourceAlways:
	default:
		return fmt.Errorf("upstream '%s': upstreams[].evm.subscriptionSource '%s' is invalid, must be one of: %s, %s, %s", u.Id, e.SubscriptionSource, SubscriptionSourceOff, SubscriptionSourceOnDemand, SubscriptionSourceAlways)
	}
	pushes := e.SubscriptionSource != "" && e.SubscriptionSource != SubscriptionSourceOff
	// A source is push only (spec §5.1): heads of any other endpoint come
	// from the block clock.
	if pushes && !util.IsWsEndpoint(u.Endpoint) {
		return fmt.Errorf("upstream '%s': upstreams[].evm.subscriptionSource %s needs a ws or wss endpoint, %s is not one", u.Id, e.SubscriptionSource, util.RedactEndpoint(u.Endpoint))
	}

	if e.StatePollerInterval == 0 {
		return fmt.Errorf("upstream.*.evm.statePollerInterval is required")
	}
	if e.FinalizedPollerDebounce.Duration() < 0 {
		return fmt.Errorf("upstream.*.evm.finalizedPollerDebounce must be greater than or equal to 0")
	}
	// Shadow upstreams never join the network's upstreams, so intake would
	// drop every header they feed.
	if pushes && u.IsShadow() {
		return fmt.Errorf("upstream '%s': evm.subscriptionSource %s is invalid on a shadow upstream, only off", u.Id, e.SubscriptionSource)
	}
	// NodeType deprecated; keep syntax validation for back-compat only
	if e.NodeType != "" {
		allowed := []EvmNodeType{
			EvmNodeTypeUnknown,
			EvmNodeTypeArchive,
			EvmNodeTypeFull,
		}
		if !slices.Contains(allowed, e.NodeType) {
			return fmt.Errorf("upstream.*.evm.nodeType '%s' is invalid must be one of: %v", e.NodeType, allowed)
		}
	}

	// Validate block availability config when provided
	if e.BlockAvailability != nil {
		if err := e.BlockAvailability.Validate(); err != nil {
			return err
		}
	}
	if m := e.Multicall3; m != nil {
		if m.MaxWait <= 0 {
			return fmt.Errorf("upstream.*.evm.multicall3.maxWait must be greater than 0")
		}
		if m.MaxCalls < 2 {
			return fmt.Errorf("upstream.*.evm.multicall3.maxCalls must be at least 2")
		}
		for _, a := range m.BypassContracts {
			if raw, err := HexToBytes(a); err != nil || len(raw) != 20 {
				return fmt.Errorf("upstream.*.evm.multicall3.bypassContracts entry '%s' is not a 20-byte hex address", a)
			}
		}
	}

	return nil
}

// Validate block availability config
func (c *EvmBlockAvailabilityConfig) Validate() error {
	if c.Lower != nil {
		if err := c.Lower.Validate(); err != nil {
			return fmt.Errorf("upstream.*.evm.blockAvailability.lower is invalid: %w", err)
		}
	}
	if c.Upper != nil {
		if err := c.Upper.Validate(); err != nil {
			return fmt.Errorf("upstream.*.evm.blockAvailability.upper is invalid: %w", err)
		}
	}

	// If both exact blocks are provided, ensure lower <= upper
	if c.Lower != nil && c.Upper != nil && c.Lower.ExactBlock != nil && c.Upper.ExactBlock != nil {
		if *c.Lower.ExactBlock > *c.Upper.ExactBlock {
			return fmt.Errorf("upstream.*.evm.blockAvailability.lower.exactBlock must be <= upper.exactBlock")
		}
	}

	// If both are relative to latest, ensure (latest - lower) <= (latest - upper) ⇒ lower.latestBlockMinus >= upper.latestBlockMinus
	if c.Lower != nil && c.Upper != nil && c.Lower.LatestBlockMinus != nil && c.Upper.LatestBlockMinus != nil {
		if *c.Lower.LatestBlockMinus < *c.Upper.LatestBlockMinus {
			return fmt.Errorf("upstream.*.evm.blockAvailability: when both bounds are latestBlockMinus, lower.latestBlockMinus must be >= upper.latestBlockMinus")
		}
	}

	// If both are relative to earliest, ensure (earliest + lower) <= (earliest + upper) ⇒ lower.earliestBlockPlus <= upper.earliestBlockPlus
	if c.Lower != nil && c.Upper != nil && c.Lower.EarliestBlockPlus != nil && c.Upper.EarliestBlockPlus != nil {
		if *c.Lower.EarliestBlockPlus > *c.Upper.EarliestBlockPlus {
			return fmt.Errorf("upstream.*.evm.blockAvailability: when both bounds are earliestBlockPlus, lower.earliestBlockPlus must be <= upper.earliestBlockPlus")
		}
	}

	return nil
}

func (b *EvmAvailabilityBoundConfig) Validate() error {
	setCount := 0
	if b.ExactBlock != nil {
		setCount++
	}
	if b.LatestBlockMinus != nil {
		setCount++
	}
	if b.EarliestBlockPlus != nil {
		setCount++
	}
	if setCount == 0 {
		return fmt.Errorf("bound must set exactly one of: exactBlock, latestBlockMinus, earliestBlockPlus")
	}
	if setCount > 1 {
		return fmt.Errorf("bound fields exactBlock, latestBlockMinus, earliestBlockPlus are mutually exclusive")
	}

	// exactBlock: probe must be empty and updateRate must be 0
	if b.ExactBlock != nil {
		if b.Probe != "" {
			return fmt.Errorf("bound.probe must be empty when exactBlock is set")
		}
		if b.UpdateRate != 0 {
			return fmt.Errorf("bound.updateRate must be 0 when exactBlock is set")
		}
		if *b.ExactBlock < 0 {
			return fmt.Errorf("bound.exactBlock must be >= 0")
		}
		return nil
	}

	// Relative values must be non-negative
	if b.LatestBlockMinus != nil && *b.LatestBlockMinus < 0 {
		return fmt.Errorf("bound.latestBlockMinus must be >= 0")
	}
	if b.EarliestBlockPlus != nil && *b.EarliestBlockPlus < 0 {
		return fmt.Errorf("bound.earliestBlockPlus must be >= 0")
	}
	if b.UpdateRate < 0 {
		return fmt.Errorf("bound.updateRate must be >= 0")
	}

	// Probe validation: allow empty (defaults to blockHeader) or one of the supported values
	if b.Probe != "" {
		allowed := []EvmAvailabilityProbeType{
			EvmProbeBlockHeader,
			EvmProbeEventLogs,
			EvmProbeCallState,
			EvmProbeTraceData,
		}
		if !slices.Contains(allowed, b.Probe) {
			return fmt.Errorf("bound.probe '%s' is invalid must be one of: %v", b.Probe, allowed)
		}
	}

	// Warn: updateRate is ignored when latestBlockMinus is used
	if b.LatestBlockMinus != nil && b.UpdateRate > 0 {
		log.Warn().Msg("upstream.*.evm.blockAvailability.*.updateRate is ignored when latestBlockMinus is set; remove it or set to 0")
	}

	return nil
}

func (f *FailsafeConfig) Validate() error {
	// Validate MatchMethod - empty string is not allowed
	if f.MatchMethod == "" {
		return fmt.Errorf("failsafe.matchMethod cannot be empty, use '*' to match any method")
	}

	switch f.MatchRequestKind {
	case "", "*", "user":
	case "internal":
		return fmt.Errorf("failsafe.matchRequestKind 'internal' is deleted: no eRPC-own request (tracker fetch, head poll, probe) goes through a failsafe policy; remove it")
	default:
		return fmt.Errorf("failsafe.matchRequestKind '%s' is invalid, must be one of: user | *", f.MatchRequestKind)
	}

	for _, c := range f.MatchCommitment {
		switch c {
		case "none", "processed", "confirmed", "finalized":
		default:
			return fmt.Errorf("failsafe.matchCommitment '%s' is invalid, must be one of: none | processed | confirmed | finalized", c)
		}
	}

	if f.Timeout != nil {
		if err := f.Timeout.Validate(); err != nil {
			return err
		}
	}
	if f.Retry != nil {
		if err := f.Retry.Validate(); err != nil {
			return err
		}
	}
	if f.Hedge != nil {
		if err := f.Hedge.Validate(); err != nil {
			return err
		}
	}
	if f.CircuitBreaker != nil {
		if err := f.CircuitBreaker.Validate(); err != nil {
			return err
		}
	}
	if f.Consensus != nil {
		if err := f.Consensus.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (t *TimeoutPolicyConfig) Validate() error {
	if t.Duration == nil {
		return fmt.Errorf("upstream.*.failsafe.timeout.duration is required")
	}
	return t.Duration.validate("upstream.*.failsafe.timeout.duration")
}

func (r *RetryPolicyConfig) Validate() error {
	if r.BackoffFactor <= 0 {
		return fmt.Errorf("upstream.*.failsafe.retry.backoffFactor must be greater than 0")
	}
	if r.BackoffMaxDelay == 0 {
		return fmt.Errorf("upstream.*.failsafe.retry.backoffMaxDelay is required")
	}
	return nil
}

func (h *HedgePolicyConfig) Validate() error {
	if h.Delay == nil || h.Delay.IsZero() {
		return fmt.Errorf("failsafe.hedge.delay is required")
	}
	for i, tag := range h.SkipTags {
		if strings.TrimSpace(tag) == "" {
			return fmt.Errorf("failsafe.hedge.skipTags[%d] must not be empty", i)
		}
	}
	return h.Delay.validate("failsafe.hedge.delay")
}

func (c *CircuitBreakerPolicyConfig) Validate() error {
	if c.HalfOpenAfter == 0 {
		return fmt.Errorf("failsafe.circuitBreaker.halfOpenAfter is required")
	}
	if c.FailureThresholdCapacity <= 0 {
		return fmt.Errorf("failsafe.circuitBreaker.failureThresholdCapacity must be greater than 0")
	}
	if c.FailureThresholdCount <= 0 {
		return fmt.Errorf("failsafe.circuitBreaker.failureThresholdCount must be greater than 0")
	}
	if c.FailureThresholdCount > c.FailureThresholdCapacity {
		return fmt.Errorf("failsafe.circuitBreaker.failureThresholdCount must be less than or equal to failureThresholdCapacity")
	}
	if c.SuccessThresholdCount <= 0 {
		return fmt.Errorf("failsafe.circuitBreaker.successThresholdCount must be greater than 0")
	}
	if c.SuccessThresholdCapacity <= 0 {
		return fmt.Errorf("failsafe.circuitBreaker.successThresholdCapacity must be greater than 0")
	}
	if c.SuccessThresholdCount > c.SuccessThresholdCapacity {
		return fmt.Errorf("failsafe.circuitBreaker.successThresholdCount must be less than or equal to failureThresholdCapacity")
	}
	return nil
}

// lookupMethodFields resolves a per-method field list with the same
// exact-first / case-insensitive precedence used at runtime for
// blockEvidenceFields and ignoreFields. Returns the matched key so callers
// can cite it in errors.
func lookupMethodFields(defs map[string][]string, method string) ([]string, string, bool) {
	if len(defs) == 0 || method == "" {
		return nil, "", false
	}
	if fields, ok := defs[method]; ok {
		return fields, method, true
	}
	var bestKey string
	var best []string
	var found bool
	for k, v := range defs {
		if !strings.EqualFold(k, method) {
			continue
		}
		if !found || k < bestKey {
			bestKey, best, found = k, v, true
		}
	}
	return best, bestKey, found
}

func (c *ConsensusPolicyConfig) Validate() error {
	if c.MaxParticipants <= 0 {
		return fmt.Errorf("consensus.maxParticipants must be greater than 0")
	}
	if c.AgreementThreshold <= 0 {
		return fmt.Errorf("consensus.agreementThreshold must be greater than 0")
	}
	if c.MaxParticipants < c.AgreementThreshold {
		return fmt.Errorf("consensus.maxParticipants must be greater than or equal to agreementThreshold")
	}
	if c.TiebreakerDelay != nil {
		if c.TiebreakerDelay.Base < 0 || c.TiebreakerDelay.Min < 0 || c.TiebreakerDelay.Max < 0 {
			return fmt.Errorf("consensus.tiebreakerDelay durations must not be negative")
		}
		if err := c.TiebreakerDelay.validate("consensus.tiebreakerDelay"); err != nil {
			return err
		}
	}
	if c.PunishMisbehavior != nil {
		if err := c.PunishMisbehavior.Validate(); err != nil {
			return err
		}
	}

	// Validate misbehavior export destination when provided
	if c.MisbehaviorsDestination != nil {
		if err := c.MisbehaviorsDestination.Validate(); err != nil {
			return fmt.Errorf("consensus.misbehaviorsDestination is invalid: %w", err)
		}
	}

	anyWaivable := false
	haveNeverWaivableFloor := false
	for i, rp := range c.RequiredParticipants {
		if rp == nil {
			return fmt.Errorf("consensus.requiredParticipants[%d] must not be null", i)
		}
		if strings.TrimSpace(rp.Tag) == "" {
			return fmt.Errorf("consensus.requiredParticipants[%d].tag is required", i)
		}
		if rp.MinParticipants <= 0 {
			return fmt.Errorf("consensus.requiredParticipants[%d].minParticipants must be greater than 0", i)
		}
		if rp.MinParticipants > c.MaxParticipants {
			return fmt.Errorf("consensus.requiredParticipants[%d].minParticipants (%d) cannot exceed maxParticipants (%d)", i, rp.MinParticipants, c.MaxParticipants)
		}
		if rp.MinAgreement < 0 {
			return fmt.Errorf("consensus.requiredParticipants[%d].minAgreement must not be negative", i)
		}
		if rp.MinAgreement > rp.MinParticipants {
			return fmt.Errorf("consensus.requiredParticipants[%d].minAgreement (%d) cannot exceed minParticipants (%d): the pool quota must invite at least as many matching upstreams as the winning group is required to contain", i, rp.MinAgreement, rp.MinParticipants)
		}
		if rp.RetentionBlocks < 0 {
			return fmt.Errorf("consensus.requiredParticipants[%d].retentionBlocks must not be negative", i)
		}
		if rp.WaiveAgreementOnEmptyOutsideRetention && rp.RetentionBlocks <= 0 {
			return fmt.Errorf("consensus.requiredParticipants[%d] uses waiveAgreementOnEmptyOutsideRetention but sets no retentionBlocks > 0: without a retention boundary the empty-waiver can never prove a block is outside range and would never fire", i)
		}
		if rp.WaiveAgreementOnMissingData || rp.WaiveAgreementOnEmptyOutsideRetention {
			anyWaivable = true
		} else if rp.MinAgreement > 0 {
			// A never-waivable entry that actually enforces a quota. Entries with
			// minAgreement<=0 are skipped by anyAgreementQuota /
			// resultsSatisfyAgreementQuotas (consensus/quota.go), so they enforce
			// nothing and cannot serve as the floor.
			haveNeverWaivableFloor = true
		}
	}
	// R9: a policy that opts into a waiver (MissingData or empty-outside-retention)
	// must keep a floor — at least one never-waivable entry with minAgreement>0 —
	// so the round can never be reduced to only-waivable quotas that all release
	// at once.
	if anyWaivable && !haveNeverWaivableFloor {
		return fmt.Errorf("consensus.requiredParticipants: a policy using waiveAgreementOnMissingData or waiveAgreementOnEmptyOutsideRetention must also keep at least one never-waivable entry with minAgreement > 0 (the waivable quotas cannot be the only floor)")
	}
	// An evidence path that is also ignored would let differing block numbers
	// collapse into one winner group while the waiver reads the block from a
	// size-selected response. An ignore path that is an ancestor of the
	// evidence path strips it too (ignoreFields["receipt"] removes
	// receipt.blockNumber). Method lookup matches runtime methodFields.
	for method, evidencePaths := range c.BlockEvidenceFields {
		ignored, ignoreKey, found := lookupMethodFields(c.IgnoreFields, method)
		if !found {
			continue
		}
		for _, ep := range evidencePaths {
			for _, ip := range ignored {
				if ip == ep || strings.HasPrefix(ep, ip+".") {
					return fmt.Errorf("consensus.blockEvidenceFields[%q] path %q is also listed in ignoreFields[%q]: evidence fields must not be ignored or the waiver's block can disagree with the winning group", method, ep, ignoreKey)
				}
			}
		}
	}
	// extractFieldValues reads only "result", a flat field of a result object,
	// or "*.field" over an array result. A nested path resolves to nothing at
	// runtime and would silently never waive.
	for method, paths := range c.BlockEvidenceFields {
		for _, ep := range paths {
			if ep == "result" || strings.HasPrefix(ep, "*.") {
				continue
			}
			if strings.Contains(ep, ".") {
				return fmt.Errorf("consensus.blockEvidenceFields[%q] path %q is unsupported: use \"result\", a flat field (e.g. \"blockNumber\"), or an array wildcard \"*.field\"", method, ep)
			}
		}
	}
	// Smoke-compile the custom-policy eval function so a syntactically broken
	// selector fails at load time rather than falling closed on every request.
	if c.CustomPolicy != nil {
		if strings.TrimSpace(c.CustomPolicy.EvalFunction) == "" {
			return fmt.Errorf("consensus.customPolicy.evalFunction is required when customPolicy is set")
		}
		// Zero is the SetDefaults sentinel (→ 50ms). Negative would disable the
		// hard wall-clock cap and let a runaway eval hang request goroutines.
		if c.CustomPolicy.EvalTimeout < 0 {
			return fmt.Errorf("consensus.customPolicy.evalTimeout must be >= 0 (got %s); omit or use 0 for the default", c.CustomPolicy.EvalTimeout)
		}
		if _, err := sobek.Compile("consensus-policy.js", "("+c.CustomPolicy.EvalFunction+")", false); err != nil {
			return fmt.Errorf("consensus.customPolicy.evalFunction failed to compile: %w", err)
		}
	}

	// Validate every named policy the selector can choose from. Selection is
	// top-level only, so a nested customPolicy/policies on a named policy is
	// inert — reject it so operators are not misled into thinking it nests.
	// Extends is resolved in SetDefaults before Validate runs on a live config;
	// at validation time Extends should already be cleared, but an unresolved
	// Extends pointing at an unknown/nested base is still rejected here for
	// callers that Validate without SetDefaults.
	for name, p := range c.Policies {
		if p == nil {
			return fmt.Errorf("consensus.policies[%q] must not be null", name)
		}
		if trimmed := strings.TrimSpace(name); trimmed != name {
			return fmt.Errorf("consensus.policies[%q] has surrounding whitespace: the header value is trimmed on the wire to %q, so it would be indistinguishable from %q — pick a canonical name", name, trimmed, ConsensusDefaultPolicyName)
		}
		if name == ConsensusDefaultPolicyName {
			return fmt.Errorf("consensus.policies[%q] uses the reserved name %q, which labels the fail-closed inline default in the consensus_policy metric and X-ERPC-Consensus-Policy header; pick another name", name, ConsensusDefaultPolicyName)
		}
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("consensus.policies keys must be non-empty: an empty name is reserved for the inline default selector result and can never be selected")
		}
		if p.CustomPolicy != nil || len(p.Policies) > 0 {
			return fmt.Errorf("consensus.policies[%q] must not itself define customPolicy or policies: selection happens once at the top level", name)
		}
		if base := strings.TrimSpace(p.Extends); base != "" {
			if base == ConsensusDefaultPolicyName {
				// ok — inline default
			} else if b, ok := c.Policies[base]; !ok || b == nil {
				return fmt.Errorf("consensus.policies[%q].extends references unknown base %q", name, base)
			} else if strings.TrimSpace(b.Extends) != "" {
				return fmt.Errorf("consensus.policies[%q].extends %q is itself an extends policy; only one-level extends is supported in v1", name, base)
			}
		}
		if err := p.Validate(); err != nil {
			return fmt.Errorf("consensus.policies[%q] is invalid: %w", name, err)
		}
	}

	// R10: two policies (the inline default + any named policy) must not share
	// an S3 misbehaviorsDestination.path unless each colliding policy's
	// filePattern carries {timestampMs} — without it two exporters resolve the
	// same object key and overwrite each other.
	if err := validateConsensusS3PathCollisions(c); err != nil {
		return err
	}

	// Named policies share one misbehavior limiter + sitout map (feature §4.4).
	// Differing punishMisbehavior settings would make first-touch win for the
	// shared rate limiter — reject that at load so every selectable policy
	// enforces the same disputeThreshold / disputeWindow / sitOutPenalty.
	if err := validateConsensusSharedPunishMisbehavior(c); err != nil {
		return err
	}

	return nil
}

// validateConsensusSharedPunishMisbehavior requires the inline default and every
// named policy to carry identical PunishMisbehavior (including all-nil).
func validateConsensusSharedPunishMisbehavior(c *ConsensusPolicyConfig) error {
	if len(c.Policies) == 0 {
		return nil
	}
	type named struct {
		name string
		cfg  *PunishMisbehaviorConfig
	}
	all := []named{{name: "<default>", cfg: c.PunishMisbehavior}}
	for name, p := range c.Policies {
		if p == nil {
			continue
		}
		all = append(all, named{name: name, cfg: p.PunishMisbehavior})
	}
	ref := all[0]
	for _, other := range all[1:] {
		if punishMisbehaviorEqual(ref.cfg, other.cfg) {
			continue
		}
		return fmt.Errorf("consensus.policies[%q].punishMisbehavior must match consensus.punishMisbehavior (and every other named policy): the misbehavior limiter is shared across policies, so disputeThreshold / disputeWindow / sitOutPenalty cannot differ", other.name)
	}
	return nil
}

func punishMisbehaviorEqual(a, b *PunishMisbehaviorConfig) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.DisputeThreshold == b.DisputeThreshold &&
		a.DisputeWindow == b.DisputeWindow &&
		a.SitOutPenalty == b.SitOutPenalty
}

// validateConsensusS3PathCollisions enforces R10 across the inline default
// policy and every named policy for both S3 and file destinations that share
// a path. Shared destinations require `{timestampMs}` and `{policy}` so
// concurrent exporters cannot overwrite or interleave into the same object/file.
func validateConsensusS3PathCollisions(c *ConsensusPolicyConfig) error {
	type policyDest struct {
		name string
		dest *MisbehaviorsDestinationConfig
		kind string // "s3" or "file"
	}
	var dests []policyDest
	collect := func(name string, cfg *ConsensusPolicyConfig) {
		if cfg == nil || cfg.MisbehaviorsDestination == nil {
			return
		}
		t := strings.ToLower(string(cfg.MisbehaviorsDestination.Type))
		switch t {
		case string(MisbehaviorsDestinationTypeS3):
			dests = append(dests, policyDest{name: name, dest: cfg.MisbehaviorsDestination, kind: "s3"})
		case string(MisbehaviorsDestinationTypeFile), "":
			dests = append(dests, policyDest{name: name, dest: cfg.MisbehaviorsDestination, kind: "file"})
		}
	}
	collect(ConsensusDefaultPolicyName, c)
	for name, p := range c.Policies {
		collect(name, p)
	}

	byPath := make(map[string][]policyDest, len(dests))
	for _, d := range dests {
		key := d.kind + ":"
		if d.kind == "s3" {
			key += canonicalizeS3MisbehaviorPath(d.dest.Path)
		} else {
			key += filepath.Clean(d.dest.Path)
		}
		byPath[key] = append(byPath[key], d)
	}
	for path, group := range byPath {
		if len(group) < 2 {
			continue
		}
		// {policy} is substituted via ConsensusPolicyObjectKeyComponent —
		// injective over the raw policy name — so sanitizeForFilename
		// collisions (e.g. "a/b" vs "a_b") cannot collapse keys/filenames.
		seenHex := make(map[string]string, len(group))
		for _, d := range group {
			label := "S3"
			if d.kind == "file" {
				label = "file"
			}
			if !strings.Contains(d.dest.FilePattern, "{timestampMs}") {
				return fmt.Errorf("consensus policies %q and others share the %s misbehaviorsDestination.path %q but %q's filePattern %q does not contain {timestampMs}; without it the exporters overwrite each other's objects", d.name, label, path, d.name, d.dest.FilePattern)
			}
			if !strings.Contains(d.dest.FilePattern, "{policy}") {
				return fmt.Errorf("consensus policies %q and others share the %s misbehaviorsDestination.path %q but %q's filePattern %q does not contain {policy}; without a policy discriminator concurrent exporters can write the same file/object even with {timestampMs}", d.name, label, path, d.name, d.dest.FilePattern)
			}
			hexName := ConsensusPolicyObjectKeyComponent(d.name)
			if prev, ok := seenHex[hexName]; ok {
				return fmt.Errorf("consensus policies %q and %q share the %s misbehaviorsDestination.path %q and resolve to the same {policy} discriminator %q (ConsensusPolicyObjectKeyComponent must stay injective)", prev, d.name, label, path, hexName)
			}
			seenHex[hexName] = d.name
		}
	}
	return nil
}

// canonicalizeS3MisbehaviorPath normalizes an S3 URI for R10 collision
// grouping the same way the exporter's parseS3Path treats destinations:
// lowercase scheme/bucket only, preserve key-prefix case, ensure a non-empty
// prefix ends with "/". Lowercasing the prefix would falsely collide
// `s3://bucket/Logs` with `s3://bucket/logs`.
func canonicalizeS3MisbehaviorPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "s3://") {
		return lower
	}
	rest := trimmed[len("s3://"):] // keep original case for the path portion
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		return lower
	}
	bucket := strings.ToLower(parts[0])
	if len(parts) == 1 || parts[1] == "" {
		return "s3://" + bucket
	}
	prefix := parts[1]
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return "s3://" + bucket + "/" + prefix
}

// Validate validates the MisbehaviorsDestinationConfig
func (c *MisbehaviorsDestinationConfig) Validate() error {
	t := strings.ToLower(string(c.Type))
	switch t {
	case string(MisbehaviorsDestinationTypeFile), "":
		// File destination requires absolute path
		if strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("consensus.misbehaviorsDestination.path is required for file destination")
		}
		if !strings.HasPrefix(c.Path, "/") {
			return fmt.Errorf("consensus.misbehaviorsDestination.path must be an absolute path for file destination")
		}
	case string(MisbehaviorsDestinationTypeS3):
		if strings.TrimSpace(c.Path) == "" {
			return fmt.Errorf("consensus.misbehaviorsDestination.path is required for s3 destination (e.g., s3://bucket/prefix)")
		}
		if !strings.HasPrefix(strings.ToLower(c.Path), "s3://") {
			return fmt.Errorf("consensus.misbehaviorsDestination.path must start with s3:// for s3 destination")
		}
		// Delegate to S3 config validation
		if c.S3 == nil {
			return fmt.Errorf("consensus.misbehaviorsDestination.s3 is required when type is 's3'")
		}
		if err := c.S3.Validate(); err != nil {
			return fmt.Errorf("consensus.misbehaviorsDestination.s3 is invalid: %w", err)
		}
	default:
		return fmt.Errorf("consensus.misbehaviorsDestination.type must be 'file' or 's3'")
	}
	return nil
}

// Validate validates S3 flush configuration
func (c *S3FlushConfig) Validate() error {
	if c.MaxRecords < 0 {
		return fmt.Errorf("s3.maxRecords must be >= 0")
	}
	if c.MaxSize < 0 {
		return fmt.Errorf("s3.maxSize must be >= 0")
	}
	if c.FlushInterval < 0 {
		return fmt.Errorf("s3.flushInterval must be >= 0")
	}
	if c.Endpoint != "" {
		if u, err := url.Parse(c.Endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("s3.endpoint must be a valid http(s) URL, got %q", c.Endpoint)
		}
	}
	if c.Credentials != nil {
		mode := strings.ToLower(strings.TrimSpace(c.Credentials.Mode))
		switch mode {
		case "env":
			// ok
		case "file":
			if strings.TrimSpace(c.Credentials.CredentialsFile) == "" {
				return fmt.Errorf("s3.credentials.credentialsFile is required when mode is 'file'")
			}
			if strings.TrimSpace(c.Credentials.Profile) == "" {
				return fmt.Errorf("s3.credentials.profile is required when mode is 'file'")
			}
		case "secret":
			if strings.TrimSpace(c.Credentials.AccessKeyID) == "" || strings.TrimSpace(c.Credentials.SecretAccessKey) == "" {
				return fmt.Errorf("s3.credentials.accessKeyID and secretAccessKey are required when mode is 'secret'")
			}
		case "":
			// default chain; ok
		default:
			return fmt.Errorf("s3.credentials.mode must be one of: env, file, secret")
		}
	}
	return nil
}

func (p *PunishMisbehaviorConfig) Validate() error {
	if p.DisputeThreshold <= 0 {
		return fmt.Errorf("consensus.punishMisbehavior.disputeThreshold must be greater than 0")
	}
	if p.DisputeWindow <= 0 {
		return fmt.Errorf("consensus.punishMisbehavior.disputeWindow must be greater than 0")
	}
	if p.SitOutPenalty <= 0 {
		return fmt.Errorf("consensus.punishMisbehavior.sitOutPenalty must be greater than 0")
	}
	return nil
}

func (j *JsonRpcUpstreamConfig) Validate(c *Config) error {
	if j.SupportsBatch != nil && *j.SupportsBatch {
		if j.BatchMaxWait == 0 {
			return fmt.Errorf("jsonRpc.batchMaxWait is required and must be greater than 0")
		}
		if j.BatchMaxSize <= 0 {
			return fmt.Errorf("jsonRpc.batchMaxSize must be greater than 0")
		}
	}
	if j.ProxyPool != "" {
		found := false
		allIds := []string{}
		for _, pool := range c.ProxyPools {
			allIds = append(allIds, pool.ID)
			if pool.ID == j.ProxyPool {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("jsonRpc.proxyPool '%s' does not exist in configured proxyPools, must be one of: %v", j.ProxyPool, allIds)
		}
	}
	return nil
}

func (r *RateLimitAutoTuneConfig) Validate() error {
	if r.Enabled == nil || !*r.Enabled {
		return nil
	}
	if r.AdjustmentPeriod == 0 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.adjustmentPeriod is required")
	}
	if r.ErrorRateThreshold <= 0 || r.ErrorRateThreshold > 1 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.errorRateThreshold must be greater than 0 and less than 1")
	}
	if r.IncreaseFactor <= 1 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.increaseFactor must be greater than 1")
	}
	if r.DecreaseFactor <= 0 || r.DecreaseFactor >= 1 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.decreaseFactor must be greater than 0 and less than 1")
	}
	if r.MinBudget < 0 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.minBudget must be greater than or equal to 0")
	}
	if r.MaxBudget < 0 {
		return fmt.Errorf("upstream.*.rateLimitAutoTune.maxBudget must be greater than or equal to 0")
	}
	return nil
}

func (n *NetworkConfig) Validate(c *Config) error {
	if n.Architecture == "" {
		return fmt.Errorf("network.*.architecture is required")
	}
	if n.Architecture == "evm" && n.Evm == nil {
		return fmt.Errorf("network.*.evm is required for evm networks")
	}
	if n.Architecture == ArchitectureSvm && n.Svm == nil {
		return fmt.Errorf("network.*.svm is required for svm networks")
	}
	if n.Evm != nil {
		if err := n.Evm.Validate(); err != nil {
			return err
		}
	}
	if n.Svm != nil {
		if err := n.Svm.Validate(); err != nil {
			return err
		}
	}
	if n.Failsafe != nil {
		for _, fs := range n.Failsafe {
			if err := fs.Validate(); err != nil {
				return err
			}
		}
	}
	if n.SelectionPolicy != nil {
		if err := n.SelectionPolicy.Validate(); err != nil {
			return err
		}
	}
	if n.RateLimitBudget != "" {
		if !c.HasRateLimiterBudget(n.RateLimitBudget) {
			return fmt.Errorf("network.*.rateLimitBudget '%s' does not exist in config.rateLimiters", n.RateLimitBudget)
		}
	}
	if n.Alias != "" {
		// Check if alias contains only valid characters (alphanumeric, dash, underscore)
		if !util.IsValidIdentifier(n.Alias) {
			return fmt.Errorf("network.*.alias '%s' must contain only alphanumeric characters, dash, or underscore", n.Alias)
		}
	}
	if err := validateCacheKeySuffix("network.*.cacheKeySuffix", n.CacheKeySuffix); err != nil {
		return err
	}
	if n.MaxClientBatchSize != nil && *n.MaxClientBatchSize < 0 {
		return fmt.Errorf("network.*.maxClientBatchSize must be 0 (no limit) or greater, got %d", *n.MaxClientBatchSize)
	}
	if n.MaxResponseBytes != nil && *n.MaxResponseBytes < 0 {
		return fmt.Errorf("network.*.maxResponseBytes must be 0 (no limit) or greater, got %d", *n.MaxResponseBytes)
	}
	for i, sr := range n.StaticResponses {
		if err := sr.Validate(); err != nil {
			return fmt.Errorf("network.*.staticResponses[%d]: %w", i, err)
		}
	}
	if err := n.Integrity.Validate(); err != nil {
		return fmt.Errorf("network.*: %w", err)
	}
	return nil
}

func (n *NetworkDefaults) Validate() error {
	if n == nil {
		return nil
	}
	if n.MaxClientBatchSize != nil && *n.MaxClientBatchSize < 0 {
		return fmt.Errorf("networkDefaults.maxClientBatchSize must be 0 (no limit) or greater, got %d", *n.MaxClientBatchSize)
	}
	if n.MaxResponseBytes != nil && *n.MaxResponseBytes < 0 {
		return fmt.Errorf("networkDefaults.maxResponseBytes must be 0 (no limit) or greater, got %d", *n.MaxResponseBytes)
	}
	if n.Evm != nil {
		if err := n.Evm.VirtualFilters.Validate("networkDefaults.evm.virtualFilters"); err != nil {
			return err
		}
		if n.Evm.HeadClockMinInterval.Duration() < 0 {
			return fmt.Errorf("networkDefaults.evm.headClockMinInterval must be greater than or equal to 0")
		}
	}
	return validateCacheKeySuffix("networkDefaults.cacheKeySuffix", n.CacheKeySuffix)
}

func validateCacheKeySuffix(field, suffix string) error {
	if suffix == "" {
		return nil
	}
	if !util.IsValidIdentifier(suffix) {
		return fmt.Errorf("%s '%s' must contain only alphanumeric characters, dash, or underscore", field, suffix)
	}
	return nil
}

func (s *StaticResponseConfig) Validate() error {
	if s == nil {
		return fmt.Errorf("entry is nil")
	}
	if s.Method == "" {
		return fmt.Errorf("method is required")
	}
	if s.Response == nil {
		return fmt.Errorf("response is required")
	}
	hasResult := s.Response.Result != nil
	hasError := s.Response.Error != nil
	if hasResult && hasError {
		return fmt.Errorf("response must set exactly one of result or error, got both")
	}
	if !hasResult && !hasError {
		return fmt.Errorf("response must set exactly one of result or error, got neither")
	}
	if hasError && s.Response.Error.Message == "" {
		return fmt.Errorf("response.error.message is required")
	}
	return nil
}

func (e *EvmNetworkConfig) Validate() error {
	if e.FallbackFinalityDepth == 0 {
		return fmt.Errorf("network.*.evm.fallbackFinalityDepth must be greater than 0")
	}
	if e.GetLogsMaxAllowedRange == 0 {
		return fmt.Errorf("network.*.evm.getLogsMaxAllowedRange must be greater than 0")
	}
	if e.HeadClockMinInterval.Duration() < 0 {
		return fmt.Errorf("network.*.evm.headClockMinInterval must be greater than or equal to 0")
	}
	for method := range e.LocalAnswers {
		if !slices.Contains(LocalAnswerMethods(), method) {
			return fmt.Errorf("network.*.evm.localAnswers.%s: eRPC has no local answer for this method; one of %v", method, LocalAnswerMethods())
		}
	}
	if q := e.CallGasCapQuorum; q < 0 && q != ServedTipQuorumMajority {
		return fmt.Errorf("network.*.evm.callGasCapQuorum must be an integer >= 1 or \"majority\"")
	}
	if e.ServedTip != nil {
		if q := e.ServedTip.Quorum; q < 0 && q != ServedTipQuorumMajority {
			return fmt.Errorf("network.*.evm.servedTip.quorum must be an integer >= 1 or \"majority\"")
		}
		if e.ServedTip.MaxRegressionBlocks < -1 {
			return fmt.Errorf("network.*.evm.servedTip.maxRegressionBlocks must be >= 0, or -1 to disable the regression guard (0 uses the default rollback tolerance)")
		}
		for _, m := range e.ServedTip.GuaranteedMethods {
			if err := ValidatePattern(m); err != nil {
				return fmt.Errorf("network.*.evm.servedTip.guaranteedMethods has invalid pattern %q: %w", m, err)
			}
		}
		for _, sel := range e.ServedTip.GuaranteedFor {
			if err := ValidatePattern(sel); err != nil {
				return fmt.Errorf("network.*.evm.servedTip.guaranteedFor has invalid selector %q: %w", sel, err)
			}
		}
	}
	if ct := e.ChainTracker; ct != nil {
		if ct.ReorgWindow < 0 {
			return fmt.Errorf("network.*.evm.chainTracker.reorgWindow must be >= 0")
		}
		if ct.MaxBackfill < 0 {
			return fmt.Errorf("network.*.evm.chainTracker.maxBackfill must be >= 0")
		}
	}
	if err := e.VirtualFilters.Validate("network.*.evm.virtualFilters"); err != nil {
		return err
	}
	if e.SafeBlockSource != "" {
		if err := ValidatePattern(e.SafeBlockSource); err != nil {
			return fmt.Errorf("network.*.evm.safeBlockSource has invalid selector %q: %w", e.SafeBlockSource, err)
		}
	}
	return nil
}

func (vf *EvmVirtualFiltersConfig) Validate(prefix string) error {
	if vf == nil {
		return nil
	}
	if vf.Ttl < 0 || (vf.Ttl > 0 && vf.Ttl.Duration() < time.Second) {
		return fmt.Errorf("%s.ttl must be >= 1s", prefix)
	}
	if vf.MaxBlockSpan < 0 {
		return fmt.Errorf("%s.maxBlockSpan must be >= 0", prefix)
	}
	if vf.ReorgWindow < 0 {
		return fmt.Errorf("%s.reorgWindow must be >= 0", prefix)
	}
	return nil
}

// isValidSvmSegment reports whether a chain or cluster name is usable as one
// segment of an "svm:..." network id. It delegates to IsValidNetwork so config
// validation and network-id parsing can never drift apart on what is legal
// (notably: dots are allowed here but not by util.IsValidIdentifier).
func isValidSvmSegment(seg string) bool {
	// The colon test must come first: "svm:a:b" is a legal *two*-segment network
	// id, so a colon-bearing chain or cluster would otherwise validate here and
	// only be caught by the composite check, with a much vaguer message.
	return seg != "" && !strings.Contains(seg, ":") && IsValidNetwork("svm:"+seg)
}

// Validate checks the SVM network block, mirroring EvmNetworkConfig.Validate.
// Everything rejected here would otherwise surface asynchronously at request
// time or, worse, silently disable behavior: an unrecognized commitment makes
// the injection hook a no-op (architecture/svm/hooks.go) rather than an error,
// so a typo like "finalised" quietly reverts every request to whatever each
// vendor's server-side default happens to be.
func (s *SvmNetworkConfig) Validate() error {
	if s.Cluster == "" {
		return fmt.Errorf("network.*.svm.cluster is required (e.g. mainnet-beta, devnet)")
	}
	// Chain is optional — empty legally means solana, which keeps the network id
	// at the pre-multi-chain "svm:<cluster>" shape. Validate it, don't reject it.
	if s.Chain != "" && !isValidSvmSegment(s.Chain) {
		return fmt.Errorf("network.*.svm.chain '%s' is invalid, must contain only alphanumeric characters, dash, underscore, or dot", s.Chain)
	}
	if !isValidSvmSegment(s.Cluster) {
		return fmt.Errorf("network.*.svm.cluster '%s' is invalid, must contain only alphanumeric characters, dash, underscore, or dot", s.Cluster)
	}
	// Belt-and-braces on the derived id: the pieces are legal individually, so
	// this only fires if SvmNetworkId's composition rules ever change.
	if ntwId := util.SvmNetworkId(s.Chain, s.Cluster); !IsValidNetwork(ntwId) {
		return fmt.Errorf("network.*.svm derives an invalid network id '%s' from chain '%s' and cluster '%s'", ntwId, s.Chain, s.Cluster)
	}
	// Matched case-insensitively because the injection hooks lowercase before
	// comparing; empty means "inject nothing" and is a legal opt-out.
	switch strings.ToLower(s.Commitment) {
	case "", "processed", "confirmed", "finalized":
	default:
		return fmt.Errorf("network.*.svm.commitment '%s' is invalid, must be one of: processed, confirmed, finalized", s.Commitment)
	}
	if s.StatePollerDebounce.Duration() < 0 {
		return fmt.Errorf("network.*.svm.statePollerDebounce must be greater than or equal to 0")
	}
	// nil is "unset" (SetDefaults fills 100) and 0 is the documented disable
	// switch; only a negative value is meaningless.
	if s.MaxFinalizedSlotLag != nil && *s.MaxFinalizedSlotLag < 0 {
		return fmt.Errorf("network.*.svm.maxFinalizedSlotLag must be greater than or equal to 0 (0 disables the lag filter)")
	}
	return nil
}

// Validate checks the per-upstream SVM block. Cluster is what upstream.go turns
// into the upstream's networkId, so a missing one currently fails at bootstrap
// ("svm upstream %q is missing svm.cluster") long after startup reported success.
func (s *SvmUpstreamConfig) Validate(u *UpstreamConfig) error {
	if s.Cluster == "" {
		// Only fatal once the upstream is actually typed svm. UpstreamConfig
		// .SetDefaults defaults an unset Type to evm, so by validation time this
		// is decided — and an svm block inherited from upstreamDefaults onto an
		// evm upstream in a mixed project is inert, not a config error.
		if u.Type == UpstreamTypeSvm {
			return fmt.Errorf("upstream.*.svm.cluster is required for svm upstreams (e.g. mainnet-beta, devnet)")
		}
		return nil
	}
	if s.Chain != "" && !isValidSvmSegment(s.Chain) {
		return fmt.Errorf("upstream.*.svm.chain '%s' is invalid, must contain only alphanumeric characters, dash, underscore, or dot", s.Chain)
	}
	if !isValidSvmSegment(s.Cluster) {
		return fmt.Errorf("upstream.*.svm.cluster '%s' is invalid, must contain only alphanumeric characters, dash, underscore, or dot", s.Cluster)
	}
	if s.StatePollerDebounce.Duration() < 0 {
		return fmt.Errorf("upstream.*.svm.statePollerDebounce must be greater than or equal to 0")
	}
	if s.BlockAvailability != nil {
		if err := s.BlockAvailability.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (c *SvmBlockAvailabilityConfig) Validate() error {
	if c.Lower != nil {
		if err := c.Lower.Validate(); err != nil {
			return fmt.Errorf("upstream.*.svm.blockAvailability.lower is invalid: %w", err)
		}
	}
	if c.Upper != nil {
		if err := c.Upper.Validate(); err != nil {
			return fmt.Errorf("upstream.*.svm.blockAvailability.upper is invalid: %w", err)
		}
	}

	if c.Lower != nil && c.Upper != nil && c.Lower.ExactSlot != nil && c.Upper.ExactSlot != nil {
		if *c.Lower.ExactSlot > *c.Upper.ExactSlot {
			return fmt.Errorf("upstream.*.svm.blockAvailability.lower.exactSlot must be <= upper.exactSlot")
		}
	}
	if c.Lower != nil && c.Upper != nil && c.Lower.LatestSlotMinus != nil && c.Upper.LatestSlotMinus != nil {
		if *c.Lower.LatestSlotMinus < *c.Upper.LatestSlotMinus {
			return fmt.Errorf("upstream.*.svm.blockAvailability: when both bounds are latestSlotMinus, lower.latestSlotMinus must be >= upper.latestSlotMinus")
		}
	}
	if c.Lower != nil && c.Upper != nil && c.Lower.FirstAvailableSlotPlus != nil && c.Upper.FirstAvailableSlotPlus != nil {
		if *c.Lower.FirstAvailableSlotPlus > *c.Upper.FirstAvailableSlotPlus {
			return fmt.Errorf("upstream.*.svm.blockAvailability: when both bounds are firstAvailableSlotPlus, lower.firstAvailableSlotPlus must be <= upper.firstAvailableSlotPlus")
		}
	}
	return nil
}

func (b *SvmAvailabilityBoundConfig) Validate() error {
	setCount := 0
	if b.ExactSlot != nil {
		setCount++
	}
	if b.LatestSlotMinus != nil {
		setCount++
	}
	if b.FirstAvailableSlotPlus != nil {
		setCount++
	}
	if setCount == 0 {
		return fmt.Errorf("bound must set exactly one of: exactSlot, latestSlotMinus, firstAvailableSlotPlus")
	}
	if setCount > 1 {
		return fmt.Errorf("bound fields exactSlot, latestSlotMinus, firstAvailableSlotPlus are mutually exclusive")
	}
	if b.ExactSlot != nil && *b.ExactSlot < 0 {
		return fmt.Errorf("bound.exactSlot must be >= 0")
	}
	if b.LatestSlotMinus != nil && *b.LatestSlotMinus < 0 {
		return fmt.Errorf("bound.latestSlotMinus must be >= 0")
	}
	if b.FirstAvailableSlotPlus != nil && *b.FirstAvailableSlotPlus < 0 {
		return fmt.Errorf("bound.firstAvailableSlotPlus must be >= 0")
	}
	if b.UpdateRate < 0 {
		return fmt.Errorf("bound.updateRate must be >= 0")
	}
	if b.UpdateRate != 0 && b.FirstAvailableSlotPlus == nil {
		return fmt.Errorf("bound.updateRate applies only to firstAvailableSlotPlus")
	}
	return nil
}

// validateSvmUpstreamNetworkPairing catches an SVM upstream whose cluster matches
// a declared network but whose chain does not. Selection pairs on resolved chain
// AND cluster (see erpc/healthcheck.go), so such an upstream serves nothing while
// reporting itself perfectly healthy — the exact silent-misconfiguration this
// validator exists to prevent.
//
// It only fires when some network already declares that cluster, so projects that
// rely on lazy network creation (upstreams configured, networks not) are untouched.
func validateSvmUpstreamNetworkPairing(upstreams []*UpstreamConfig, networks []*NetworkConfig) error {
	for _, u := range upstreams {
		if u == nil || u.Type != UpstreamTypeSvm || u.Svm == nil || u.Svm.Cluster == "" {
			continue
		}
		upChain := ResolveSvmChain(u.Svm.Chain)
		matched, clusterDeclared := false, false
		for _, n := range networks {
			if n == nil || n.Svm == nil || n.Svm.Cluster != u.Svm.Cluster {
				continue
			}
			clusterDeclared = true
			if ResolveSvmChain(n.Svm.Chain) == upChain {
				matched = true
				break
			}
		}
		if clusterDeclared && !matched {
			return fmt.Errorf("upstream.*.svm.chain '%s' (upstream '%s') matches no network.*.svm.chain for cluster '%s'; the upstream would never be selected", upChain, u.Id, u.Svm.Cluster)
		}
	}
	return nil
}

// Validate checks the SelectionPolicyConfig against the new spec.
//
//   - All durations must be strictly positive.
//   - EvalTimeout must be < EvalInterval (otherwise a slow eval would never
//     finish before the next tick fires).
//   - The eval must compile under sobek; SetDefaults populates CompiledProgram
//     so a non-nil program here implies a clean compile.
func (c *SelectionPolicyConfig) Validate() error {
	if c.EvalInterval <= 0 {
		return fmt.Errorf("selectionPolicy.evalInterval must be greater than 0")
	}
	if c.EvalTimeout <= 0 {
		return fmt.Errorf("selectionPolicy.evalTimeout must be greater than 0")
	}
	if c.EvalTimeout >= c.EvalInterval {
		return fmt.Errorf("selectionPolicy.evalTimeout (%s) must be less than evalInterval (%s)",
			c.EvalTimeout.Duration(), c.EvalInterval.Duration())
	}
	if c.EvalFunc == "" {
		return fmt.Errorf("selectionPolicy.evalFunc is required")
	}
	// TS-loaded configs carry a `__ts_fn__:<id>` sentinel instead of a
	// compiled Program — the function lives natively on the user-script
	// runtime's `globalThis.__erpcFns` and is resolved at eval time.
	// See loadConfigFromTypescript for the full lifecycle.
	if IsTSFunctionSentinel(c.EvalFunc) {
		return nil
	}
	if c.CompiledProgram == nil {
		return fmt.Errorf("selectionPolicy.evalFunc failed to compile (CompiledProgram is nil)")
	}
	return nil
}

// --- integrity ---

// integrityCheckIDs is the catalog of known integrity check ids, registered by
// the integrity package at init time (common cannot import it — that would be
// a cycle). When empty (a build that doesn't link the integrity package), the
// unknown-id validation is skipped rather than false-failing every config.
var integrityCheckIDs = map[string]struct{}{}

// RegisterIntegrityCheckID adds a check id to the validation catalog. Called
// from the integrity package's check registrations.
func RegisterIntegrityCheckID(id string) { integrityCheckIDs[id] = struct{}{} }

// isIntegrityBehavior mirrors the runtime behavior vocabulary (evm
// parseBehavior): unrecognized values are silently ignored at runtime, so the
// only place a typo can be caught is here. The vocabulary is EXACTLY
// recordOnly | hardReject | off — the pre-release reject/soft-flag words are
// deliberately NOT accepted (fail loudly, no silent aliasing).
func isIntegrityBehavior(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "recordonly", "hardreject", "off":
		return true
	}
	return false
}

func (i *IntegrityConfig) Validate() error {
	if i == nil {
		return nil
	}
	if err := i.IntegritySettings.validate(); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(i.HeaderMode)) {
	case "", IntegrityHeaderModeOff, IntegrityHeaderModeProfiles, IntegrityHeaderModeFull:
	default:
		return fmt.Errorf("integrity.headerMode '%s' is invalid, must be one of: off | profiles | full", i.HeaderMode)
	}
	for name, p := range i.Profiles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("integrity.profiles contains an empty profile name")
		}
		if p == nil {
			continue
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("integrity.profiles.%s: %w", name, err)
		}
	}
	return nil
}

// validate checks an IntegritySettings body. Every rule here guards a silent
// runtime failure: an unknown level enables ZERO checks, an unknown check id
// does nothing, and an unknown behavior string keeps the default — none of
// which are visible without this validation.
func (s *IntegritySettings) validate() error {
	switch strings.ToLower(strings.TrimSpace(s.Level)) {
	case "", "off", "intrinsic", "corroborated", "authoritative":
	default:
		return fmt.Errorf("integrity.level '%s' is invalid (an unknown level silently enables zero checks), must be one of: off | intrinsic | corroborated | authoritative", s.Level)
	}
	for id, oc := range s.Checks {
		if len(integrityCheckIDs) > 0 {
			if _, ok := integrityCheckIDs[id]; !ok {
				known := make([]string, 0, len(integrityCheckIDs))
				for k := range integrityCheckIDs {
					known = append(known, k)
				}
				slices.Sort(known)
				return fmt.Errorf("integrity.checks.%s is not a known check id (a typo'd id silently does nothing); known ids: %s", id, strings.Join(known, ", "))
			}
		}
		if oc != nil && oc.OnFailure != "" && !isIntegrityBehavior(oc.OnFailure) {
			return fmt.Errorf("integrity.checks.%s.onFailure '%s' is invalid (an unknown value silently keeps the default), must be one of: recordOnly | hardReject | off", id, oc.OnFailure)
		}
		if id == "nullTxLookup" && oc != nil && len(oc.Params) > 0 {
			for k, v := range oc.Params {
				if k != "quorum" {
					return fmt.Errorf("integrity.checks.nullTxLookup.params.%s is not a known param; supported params: quorum", k)
				}
				raw := strings.TrimSpace(v)
				if raw == "" {
					continue
				}
				q, err := strconv.Atoi(raw)
				if err != nil || q < 2 {
					return fmt.Errorf("integrity.checks.nullTxLookup.params.quorum '%s' is invalid; must be an integer >= 2", v)
				}
			}
		}
		if id == "getLogsEmptyGate" && oc != nil && len(oc.Params) > 0 {
			for k, v := range oc.Params {
				if k != "deprioritizeTags" && k != "trustTags" {
					return fmt.Errorf("integrity.checks.getLogsEmptyGate.params.%s is not a known param; supported params: deprioritizeTags, trustTags", k)
				}
				raw := strings.TrimSpace(v)
				if raw == "" {
					continue
				}
				for _, tok := range strings.Split(raw, ",") {
					tag := strings.TrimSpace(tok)
					if tag == "" || strings.ContainsAny(tag, " \t\r\n") {
						return fmt.Errorf("integrity.checks.getLogsEmptyGate.params.%s '%s' is invalid; must be a comma-separated list of non-empty tags without internal whitespace", k, v)
					}
				}
			}
		}
	}
	if ib := s.InvalidBehavior; ib != nil {
		if ib.Finalized != "" && !isIntegrityBehavior(ib.Finalized) {
			return fmt.Errorf("integrity.invalidBehavior.finalized '%s' is invalid (an unknown value silently keeps the default), must be one of: recordOnly | hardReject | off", ib.Finalized)
		}
		if ib.Unfinalized != "" && !isIntegrityBehavior(ib.Unfinalized) {
			return fmt.Errorf("integrity.invalidBehavior.unfinalized '%s' is invalid (an unknown value silently keeps the default), must be one of: recordOnly | hardReject | off", ib.Unfinalized)
		}
	}
	if b := s.Budget; b != nil && (b.MaxPerSecond < 0 || b.MaxConcurrent < 0) {
		return fmt.Errorf("integrity.budget.maxPerSecond/maxConcurrent must be >= 0")
	}
	if f := s.Follow; f != nil && f.Interval < 0 {
		return fmt.Errorf("integrity.follow.interval must be >= 0")
	}
	if s.MisbehaviorsDestination != nil {
		if err := s.MisbehaviorsDestination.Validate(); err != nil {
			return fmt.Errorf("integrity.misbehaviorsDestination: %w", err)
		}
	}
	return nil
}
