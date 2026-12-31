package common

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"strings"

	"github.com/bytedance/sonic"
	pb "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/grafana/sobek"
	"github.com/rs/zerolog"
	"github.com/spf13/afero"
	"gopkg.in/yaml.v3"
)

var (
	// ErpcVersion is the version of eRPC, overridden at build time via ldflags.
	// Default: "dev" for development builds.
	// Build example: -ldflags="-X github.com/erpc/erpc/common.ErpcVersion=v1.0.0"
	ErpcVersion = "dev"

	// ErpcCommitSha is the git commit SHA, overridden at build time via ldflags.
	// Default: "none" for development builds.
	// Build example: -ldflags="-X github.com/erpc/erpc/common.ErpcCommitSha=abc123def"
	ErpcCommitSha = "none"

	TRUE  = true
	FALSE = false
)

// Config represents the configuration of the application.
type Config struct {
	LogLevel     string             `yaml:"logLevel,omitempty" json:"logLevel" tstype:"LogLevel"`
	ClusterKey   string             `yaml:"clusterKey,omitempty" json:"clusterKey"`
	Server       *ServerConfig      `yaml:"server,omitempty" json:"server"`
	HealthCheck  *HealthCheckConfig `yaml:"healthCheck,omitempty" json:"healthCheck"`
	Admin        *AdminConfig       `yaml:"admin,omitempty" json:"admin"`
	Database     *DatabaseConfig    `yaml:"database,omitempty" json:"database"`
	Mesh         *MeshConfig        `yaml:"mesh,omitempty" json:"mesh,omitempty"`
	Projects     []*ProjectConfig   `yaml:"projects,omitempty" json:"projects"`
	RateLimiters *RateLimiterConfig `yaml:"rateLimiters,omitempty" json:"rateLimiters"`
	Metrics      *MetricsConfig     `yaml:"metrics,omitempty" json:"metrics"`
	ProxyPools   []*ProxyPoolConfig `yaml:"proxyPools,omitempty" json:"proxyPools"`
	Tracing      *TracingConfig     `yaml:"tracing,omitempty" json:"tracing"`

	// UserScript is the compiled program of the user's TS/JS config file
	// (the WHOLE thing — imports, helpers, the createConfig call). Set
	// by `loadConfigFromTypescript`; nil for YAML configs.
	//
	// Each policy-engine pool runtime runs this program once on primer
	// (via the pool's primer hook), which:
	//   * Evaluates the user's helpers and imports natively in the
	//     runtime so closures referenced by `evalFunc` actually exist.
	//   * Populates `globalThis.__erpcFns` with the runtime-native
	//     function values discovered in the default export. The
	//     SelectionPolicy's `EvalFunc` carries the lookup ID
	//     (`__ts_fn__:fn_<n>`) rather than a stringified function
	//     source — so the function never round-trips through
	//     `.toString()` + recompile.
	//
	// Never serialized; opaque to YAML/JSON.
	UserScript *sobek.Program `yaml:"-" json:"-"`
}

// LegacyTranslateFn is the post-decode migration hook invoked by
// LoadConfig before SetDefaults. nil = no migration (canonical configs
// only). cmd/erpc/main.go wires this to legacy.TranslateFromConfig
// during init; tests that exercise legacy YAML must set it explicitly.
//
// Decoupled via a package var to avoid a circular import: this package
// owns the runtime types, and common/legacy depends on those types to
// describe the legacy shape — so legacy imports common, not the other
// way around. The hook lets common stay free of the legacy package.
var LegacyTranslateFn func(*Config) ([]string, error)

// LegacyTranslateLogger lets the caller observe deprecation warnings
// emitted by LegacyTranslateFn. If nil, warnings are dropped silently.
var LegacyTranslateLogger func(warning string)

// LoadConfig loads the configuration from the specified file.
// It supports both YAML and TypeScript (.ts) files.
func LoadConfig(fs afero.Fs, filename string, opts *DefaultOptions) (*Config, error) {
	data, err := afero.ReadFile(fs, filename)
	if err != nil {
		return nil, err
	}

	var cfg Config

	if strings.HasSuffix(filename, ".ts") || strings.HasSuffix(filename, ".js") {
		cfgPtr, err := loadConfigFromTypescript(filename)
		if err != nil {
			return nil, err
		}
		cfg = *cfgPtr
	} else {
		expandedData := []byte(os.ExpandEnv(string(data)))
		decoder := yaml.NewDecoder(bytes.NewReader(expandedData))
		decoder.KnownFields(true)
		err = decoder.Decode(&cfg)
		if err != nil {
			return nil, err
		}
	}

	if LegacyTranslateFn != nil {
		warnings, err := LegacyTranslateFn(&cfg)
		if err != nil {
			return nil, fmt.Errorf("legacy config migration: %w", err)
		}
		if LegacyTranslateLogger != nil {
			for _, w := range warnings {
				LegacyTranslateLogger(w)
			}
		}
	}

	if err := cfg.SetDefaults(opts); err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

type ServerConfig struct {
	ListenV4            *bool             `yaml:"listenV4,omitempty" json:"listenV4"`
	HttpHostV4          *string           `yaml:"httpHostV4,omitempty" json:"httpHostV4"`
	ListenV6            *bool             `yaml:"listenV6,omitempty" json:"listenV6"`
	HttpHostV6          *string           `yaml:"httpHostV6,omitempty" json:"httpHostV6"`
	HttpPort            *int              `yaml:"httpPort,omitempty" json:"httpPort"` // Deprecated: use HttpPortV4
	HttpPortV4          *int              `yaml:"httpPortV4,omitempty" json:"httpPortV4"`
	HttpPortV6          *int              `yaml:"httpPortV6,omitempty" json:"httpPortV6"`
	GrpcEnabled         *bool             `yaml:"grpcEnabled,omitempty" json:"grpcEnabled"`
	GrpcHostV4          *string           `yaml:"grpcHostV4,omitempty" json:"grpcHostV4"`
	GrpcPortV4          *int              `yaml:"grpcPortV4,omitempty" json:"grpcPortV4"`
	GrpcHostV6          *string           `yaml:"grpcHostV6,omitempty" json:"grpcHostV6"`
	GrpcPortV6          *int              `yaml:"grpcPortV6,omitempty" json:"grpcPortV6"`
	GrpcMaxRecvMsgSize  *int              `yaml:"grpcMaxRecvMsgSize,omitempty" json:"grpcMaxRecvMsgSize"`
	GrpcMaxSendMsgSize  *int              `yaml:"grpcMaxSendMsgSize,omitempty" json:"grpcMaxSendMsgSize"`
	GrpcReflection      *bool             `yaml:"grpcReflection,omitempty" json:"grpcReflection"`
	MaxTimeout          *Duration         `yaml:"maxTimeout,omitempty" json:"maxTimeout" tstype:"Duration"`
	ReadTimeout         *Duration         `yaml:"readTimeout,omitempty" json:"readTimeout" tstype:"Duration"`
	WriteTimeout        *Duration         `yaml:"writeTimeout,omitempty" json:"writeTimeout" tstype:"Duration"`
	EnableGzip          *bool             `yaml:"enableGzip,omitempty" json:"enableGzip"`
	TLS                 *TLSConfig        `yaml:"tls,omitempty" json:"tls"`
	Aliasing            *AliasingConfig   `yaml:"aliasing" json:"aliasing"`
	WaitBeforeShutdown  *Duration         `yaml:"waitBeforeShutdown,omitempty" json:"waitBeforeShutdown" tstype:"Duration"`
	WaitAfterShutdown   *Duration         `yaml:"waitAfterShutdown,omitempty" json:"waitAfterShutdown" tstype:"Duration"`
	IncludeErrorDetails *bool             `yaml:"includeErrorDetails,omitempty" json:"includeErrorDetails"`
	TrustedIPForwarders []string          `yaml:"trustedIPForwarders,omitempty" json:"trustedIPForwarders"`
	TrustedIPHeaders    []string          `yaml:"trustedIPHeaders,omitempty" json:"trustedIPHeaders"`
	ResponseHeaders     map[string]string `yaml:"responseHeaders,omitempty" json:"responseHeaders"`
	// MaxRequestBodySize caps one HTTP request body in bytes, counted after
	// gzip decompression (0 = unlimited). An over-limit body gets HTTP 413
	// and none of it runs.
	MaxRequestBodySize *int64 `yaml:"maxRequestBodySize,omitempty" json:"maxRequestBodySize"`

	WebSocket *WebSocketServerConfig `yaml:"webSocket,omitempty" json:"webSocket"`

	// ExecutionHeaders controls the per-request diagnostic headers
	// (X-ERPC-Attempts, X-ERPC-Upstreams-Tried, etc.) that expose how
	// eRPC routed and resolved each request. Defaults to "all" — set
	// "summary" to keep only counters, or "off" to disable entirely
	// (useful for low-latency / bandwidth-constrained clients).
	ExecutionHeaders *ExecutionHeadersMode `yaml:"executionHeaders,omitempty" json:"executionHeaders" tstype:"ExecutionHeadersMode"`

	// CostHeaders opts into the cost/billing response headers
	// (X-ERPC-Calls, X-ERPC-Billable, X-ERPC-Methods, X-ERPC-Credits,
	// X-ERPC-Credits-Version) on single and batch responses. Off by
	// default. Credit-unit pricing is vendor-level configuration — see
	// CreditUnitsProvider and UpstreamConfig.CreditUnits.
	CostHeaders *bool `yaml:"costHeaders,omitempty" json:"costHeaders"`
}

type WebSocketServerConfig struct {
	// Enabled accepts WebSocket upgrades on the HTTP port. Off by default:
	// with it off an upgrade request is ordinary HTTP.
	Enabled                       *bool     `yaml:"enabled,omitempty" json:"enabled"`
	ReadBufferSize                int       `yaml:"readBufferSize,omitempty" json:"readBufferSize"`
	WriteBufferSize               int       `yaml:"writeBufferSize,omitempty" json:"writeBufferSize"`
	MaxMessageSize                int64     `yaml:"maxMessageSize,omitempty" json:"maxMessageSize"`
	PingInterval                  *Duration `yaml:"pingInterval,omitempty" json:"pingInterval" tstype:"Duration"`
	MaxSubscriptionsPerConnection int       `yaml:"maxSubscriptionsPerConnection,omitempty" json:"maxSubscriptionsPerConnection"`
	// MaxConcurrentRequestsPerConnection bounds the messages a connection has
	// in flight; further frames wait (backpressure) instead of being rejected.
	// A batch is one message; its requests run concurrently, as over HTTP.
	MaxConcurrentRequestsPerConnection int `yaml:"maxConcurrentRequestsPerConnection,omitempty" json:"maxConcurrentRequestsPerConnection"`
	// MaxConnections caps concurrent client connections on this instance
	// (0 = unlimited). Unlike the per-IP cap it holds when client IPs are
	// unknown or spoofed.
	MaxConnections int `yaml:"maxConnections,omitempty" json:"maxConnections"`
	// MaxConnectionsPerIP caps concurrent client connections from one
	// resolved client IP (0 = unlimited); see trustedIPForwarders.
	MaxConnectionsPerIP int `yaml:"maxConnectionsPerIP,omitempty" json:"maxConnectionsPerIP"`
	// MaxSubscriptions caps active subscriptions across all connections on
	// this instance (0 = unlimited).
	MaxSubscriptions int `yaml:"maxSubscriptions,omitempty" json:"maxSubscriptions"`
}

// ExecutionHeadersMode controls how much per-request execution detail is
// exposed in HTTP response headers.
type ExecutionHeadersMode string

const (
	// ExecutionHeadersAll emits the full set: counters + per-upstream
	// trace (upstream IDs, outcomes, reasons, durations). Default.
	ExecutionHeadersAll ExecutionHeadersMode = "all"
	// ExecutionHeadersSummary emits only the counter triplet
	// (X-ERPC-Attempts/Retries/Hedges) + the cache-hit / final-upstream
	// markers. Skips the (potentially large) per-attempt slice headers.
	ExecutionHeadersSummary ExecutionHeadersMode = "summary"
	// ExecutionHeadersOff disables all X-ERPC-* diagnostic headers.
	ExecutionHeadersOff ExecutionHeadersMode = "off"
)

type HealthCheckConfig struct {
	Mode        HealthCheckMode `yaml:"mode,omitempty" json:"mode"`
	Auth        *AuthConfig     `yaml:"auth,omitempty" json:"auth"`
	DefaultEval string          `yaml:"defaultEval,omitempty" json:"defaultEval"`
}

type HealthCheckMode string

const (
	HealthCheckModeSimple   HealthCheckMode = "simple"
	HealthCheckModeNetworks HealthCheckMode = "networks"
	HealthCheckModeVerbose  HealthCheckMode = "verbose"
)

const (
	EvalAnyInitializedUpstreams = "any:initializedUpstreams"
	EvalAnyErrorRateBelow90     = "any:errorRateBelow90"
	EvalAllErrorRateBelow90     = "all:errorRateBelow90"
	EvalAnyErrorRateBelow100    = "any:errorRateBelow100"
	EvalAllErrorRateBelow100    = "all:errorRateBelow100"
	EvalEvmAnyChainId           = "any:evm:eth_chainId"
	EvalEvmAllChainId           = "all:evm:eth_chainId"
	EvalAllActiveUpstreams      = "all:activeUpstreams"
)

type TracingProtocol string

const (
	TracingProtocolHttp TracingProtocol = "http"
	TracingProtocolGrpc TracingProtocol = "grpc"
)

type TracingConfig struct {
	Enabled            bool              `yaml:"enabled,omitempty" json:"enabled"`
	Endpoint           string            `yaml:"endpoint,omitempty" json:"endpoint"`
	Protocol           TracingProtocol   `yaml:"protocol,omitempty" json:"protocol"`
	SampleRate         float64           `yaml:"sampleRate,omitempty" json:"sampleRate"`
	Detailed           bool              `yaml:"detailed,omitempty" json:"detailed"`
	ServiceName        string            `yaml:"serviceName,omitempty" json:"serviceName"`
	Headers            map[string]string `yaml:"headers,omitempty" json:"headers"`
	TLS                *TLSConfig        `yaml:"tls,omitempty" json:"tls"`
	ResourceAttributes map[string]string `yaml:"resourceAttributes,omitempty" json:"resourceAttributes"`

	// ForceTraceMatchers defines conditions for force-tracing requests.
	// Each matcher can specify network and/or method patterns.
	// Multiple patterns can be separated by "|" (OR within field).
	// Both network and method must match if both are specified (AND between fields).
	// If only one field is specified, only that field is checked.
	ForceTraceMatchers []*ForceTraceMatcher `yaml:"forceTraceMatchers,omitempty" json:"forceTraceMatchers"`
}

// ForceTraceMatcher defines a condition for force-tracing requests.
type ForceTraceMatcher struct {
	// Network patterns to match (e.g., "evm:1", "evm:1|evm:42161", "evm:*")
	// Multiple patterns separated by "|" act as OR conditions.
	Network string `yaml:"network,omitempty" json:"network"`

	// Method patterns to match (e.g., "eth_call", "debug_*|trace_*")
	// Multiple patterns separated by "|" act as OR conditions.
	Method string `yaml:"method,omitempty" json:"method"`
}

type AdminConfig struct {
	Auth         *AuthConfig `yaml:"auth" json:"auth"`
	CORS         *CORSConfig `yaml:"cors" json:"cors"`
	AllowMethods []string    `yaml:"allowMethods,omitempty" json:"allowMethods,omitempty"`
	DenyMethods  []string    `yaml:"denyMethods,omitempty" json:"denyMethods,omitempty"`
}

// IsMethodBlocked reports whether DenyMethods/AllowMethods block the given admin method.
// DenyMethods is evaluated first; AllowMethods can re-admit a denied method.
func (a *AdminConfig) IsMethodBlocked(method string) (bool, error) {
	if a == nil {
		return false, nil
	}
	blocked := false
	for _, pattern := range a.DenyMethods {
		match, err := WildcardMatch(pattern, method)
		if err != nil {
			return false, err
		}
		if match {
			blocked = true
			break
		}
	}
	if blocked {
		for _, pattern := range a.AllowMethods {
			match, err := WildcardMatch(pattern, method)
			if err != nil {
				return false, err
			}
			if match {
				return false, nil
			}
		}
		return true, nil
	}
	if len(a.AllowMethods) > 0 {
		for _, pattern := range a.AllowMethods {
			match, err := WildcardMatch(pattern, method)
			if err != nil {
				return false, err
			}
			if match {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}

// AllowsMethod reports whether admin is enabled with auth and permits the given method.
func (a *AdminConfig) AllowsMethod(method string) bool {
	if a == nil || a.Auth == nil {
		return false
	}
	blocked, err := a.IsMethodBlocked(method)
	return err == nil && !blocked
}

type AliasingConfig struct {
	Rules []*AliasingRuleConfig `yaml:"rules" json:"rules"`
}

type AliasingRuleConfig struct {
	MatchDomain       string `yaml:"matchDomain" json:"matchDomain"`
	ServeProject      string `yaml:"serveProject" json:"serveProject"`
	ServeArchitecture string `yaml:"serveArchitecture" json:"serveArchitecture"`
	ServeChain        string `yaml:"serveChain" json:"serveChain"`
}

type DatabaseConfig struct {
	EvmJsonRpcCache *CacheConfig       `yaml:"evmJsonRpcCache,omitempty" json:"evmJsonRpcCache"`
	SvmJsonRpcCache *CacheConfig       `yaml:"svmJsonRpcCache,omitempty" json:"svmJsonRpcCache"`
	SharedState     *SharedStateConfig `yaml:"sharedState,omitempty" json:"sharedState"`
}

type SharedStateConfig struct {
	// ClusterKey identifies the logical group for shared counters across replicas (multi-tenant friendly)
	ClusterKey string `yaml:"clusterKey,omitempty" json:"clusterKey"`
	// Connector contains the storage driver configuration (redis, postgresql, dynamodb, memory)
	Connector *ConnectorConfig `yaml:"connector,omitempty" json:"connector"`
	// FallbackTimeout is the timeout for remote storage operations (lock/get/set/publish).
	// It is a seconds-scale network timeout and NOT a foreground latency budget.
	FallbackTimeout Duration `yaml:"fallbackTimeout,omitempty" json:"fallbackTimeout" tstype:"Duration"`
	// LockTtl is the expiration for the distributed lock key in the backing store.
	// Should comfortably exceed the expected duration of remote writes.
	LockTtl Duration `yaml:"lockTtl,omitempty" json:"lockTtl" tstype:"Duration"`
	// LockMaxWait caps how long a background counter push waits for a lock another
	// instance holds (retrying every lockRetryInterval) before it relies on its publish.
	LockMaxWait Duration `yaml:"lockMaxWait,omitempty" json:"lockMaxWait" tstype:"Duration"`
	// UpdateMaxWait caps how long the foreground path will spend computing a new value
	// (e.g., polling latest block) before returning the current local value.
	UpdateMaxWait Duration `yaml:"updateMaxWait,omitempty" json:"updateMaxWait" tstype:"Duration"`
	// HeadMesh enables regional Redis head sharing and single-leader polling across
	// replicas so N pods share 1 upstream latest-block poll per interval.
	HeadMesh *HeadMeshConfig `yaml:"headMesh,omitempty" json:"headMesh,omitempty"`
}

type HeadMeshConfig struct {
	// Enabled turns on shared EVM latest-header pub/sub and single-pod poller leases.
	// Defaults to false so deployments opt in explicitly.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// KeyPrefix overrides the Redis namespace prefix for head mesh keys and pub/sub
	// channels (defaults to sharedState.clusterKey). Setting a shared regional prefix
	// lets co-located deployments (e.g. Edge + Internal) share polled headers for
	// identical upstream endpoints.
	KeyPrefix string `yaml:"keyPrefix,omitempty" json:"keyPrefix,omitempty"`
	// LeaseTtl is the TTL of the single-pod leader lease per upstream key.
	// Defaults to 15s (minimum 2s).
	LeaseTtl Duration `yaml:"leaseTtl,omitempty" json:"leaseTtl,omitempty" tstype:"Duration"`
	// FallbackAfter is the maximum staleness past an upstream's expected poll pace
	// before a follower automatically falls back to local HTTP polling.
	// Defaults to 2s (minimum 500ms).
	FallbackAfter Duration `yaml:"fallbackAfter,omitempty" json:"fallbackAfter,omitempty" tstype:"Duration"`
	// FollowerOnly disables leader election and publishing on this deployment so
	// pods only consume peer-published headers, falling back to local polling when
	// no fresh shared header arrives within FallbackAfter.
	FollowerOnly *bool `yaml:"followerOnly,omitempty" json:"followerOnly,omitempty"`
	// ObserveOnly enables shadow sampling: pods receive, validate, and count
	// peer updates (shadow_follower_skip) without skipping local upstream polls.
	ObserveOnly *bool `yaml:"observeOnly,omitempty" json:"observeOnly,omitempty"`
	// Per-pipeline enable gates (nil defaults to HeadMeshConfig.IsEnabled()).
	EvmLatest    *bool `yaml:"evmLatest,omitempty" json:"evmLatest,omitempty"`
	EvmFinalized *bool `yaml:"evmFinalized,omitempty" json:"evmFinalized,omitempty"`
	SvmSlots     *bool `yaml:"svmSlots,omitempty" json:"svmSlots,omitempty"`
	// Optional per-pipeline observe-only shadow overrides (nil falls back to ObserveOnly).
	EvmFinalizedObserveOnly *bool `yaml:"evmFinalizedObserveOnly,omitempty" json:"evmFinalizedObserveOnly,omitempty"`
	SvmSlotsObserveOnly     *bool `yaml:"svmSlotsObserveOnly,omitempty" json:"svmSlotsObserveOnly,omitempty"`
}

func (h *HeadMeshConfig) IsEnabled() bool {
	return h != nil && h.Enabled != nil && *h.Enabled
}

func (h *HeadMeshConfig) IsFollowerOnly() bool {
	return h != nil && h.FollowerOnly != nil && *h.FollowerOnly
}

func (h *HeadMeshConfig) IsObserveOnly() bool {
	return h != nil && h.ObserveOnly != nil && *h.ObserveOnly
}

func (h *HeadMeshConfig) IsEvmFinalizedObserveOnly() bool {
	if h != nil && h.EvmFinalizedObserveOnly != nil {
		return *h.EvmFinalizedObserveOnly
	}
	return h.IsObserveOnly()
}

func (h *HeadMeshConfig) IsSvmSlotsObserveOnly() bool {
	if h != nil && h.SvmSlotsObserveOnly != nil {
		return *h.SvmSlotsObserveOnly
	}
	return h.IsObserveOnly()
}

func (h *HeadMeshConfig) IsEvmLatestEnabled() bool {
	return h.IsEnabled() && (h.EvmLatest == nil || *h.EvmLatest)
}

func (h *HeadMeshConfig) IsEvmFinalizedEnabled() bool {
	return h.IsEnabled() && h.EvmFinalized != nil && *h.EvmFinalized
}

func (h *HeadMeshConfig) IsSvmSlotsEnabled() bool {
	return h.IsEnabled() && h.SvmSlots != nil && *h.SvmSlots
}

// CachingStrategy controls write-side admission when combined with a response
// cacheability mark (see AllowsCacheWrite). Cache hits are served with zero
// re-validation, so modules that decide grades (consensus in v1) mark the
// response instead of teaching the cache policy names.
type CachingStrategy string

const (
	CachingStrategyDefaultAllow  CachingStrategy = "defaultAllow"
	CachingStrategyDefaultIgnore CachingStrategy = "defaultIgnore"
)

type CacheConfig struct {
	Connectors  []*ConnectorConfig   `yaml:"connectors,omitempty" json:"connectors" tstype:"TsConnectorConfig[]"`
	Policies    []*CachePolicyConfig `yaml:"policies,omitempty" json:"policies"`
	Compression *CompressionConfig   `yaml:"compression,omitempty" json:"compression"`
	// CachingStrategy is the default write posture for unmarked responses.
	// Omit → defaultAllow (today's open write). defaultIgnore writes only when
	// a module marks the response cacheable (true).
	CachingStrategy CachingStrategy `yaml:"cachingStrategy,omitempty" json:"cachingStrategy,omitempty" tstype:"'defaultAllow' | 'defaultIgnore'"`
}

// AllowsCacheWrite applies the strategy × mark decision table for Cache.Set.
// mark nil = undecided (no module voted); true/false = explicit vote.
func AllowsCacheWrite(strategy CachingStrategy, mark *bool) bool {
	if strategy == "" {
		strategy = CachingStrategyDefaultAllow
	}
	switch strategy {
	case CachingStrategyDefaultIgnore:
		return mark != nil && *mark
	default: // defaultAllow and any unrecognized value treated as allow
		return mark == nil || *mark
	}
}

type CompressionConfig struct {
	Enabled   *bool  `yaml:"enabled,omitempty" json:"enabled"`
	Algorithm string `yaml:"algorithm,omitempty" json:"algorithm"` // "zstd" for now, can be extended
	ZstdLevel string `yaml:"zstdLevel,omitempty" json:"zstdLevel"` // "fastest", "default", "better", "best"
	Threshold int    `yaml:"threshold,omitempty" json:"threshold"` // Minimum size in bytes to compress
}

type CacheMethodConfig struct {
	ReqRefs   [][]interface{} `yaml:"reqRefs" json:"reqRefs"`
	RespRefs  [][]interface{} `yaml:"respRefs" json:"respRefs"`
	Finalized bool            `yaml:"finalized" json:"finalized"`
	Realtime  bool            `yaml:"realtime" json:"realtime"`
	Stateful  bool            `yaml:"stateful,omitempty" json:"stateful"`
	// TranslateLatestTag controls whether the method-level tag translation should convert "latest" to a concrete hex block number.
	// When nil or true, translation is enabled by default.
	TranslateLatestTag *bool `yaml:"translateLatestTag,omitempty" json:"translateLatestTag,omitempty"`
	// TranslateFinalizedTag controls whether the method-level tag translation should convert "finalized" to a concrete hex block number.
	// When nil or true, translation is enabled by default.
	TranslateFinalizedTag *bool `yaml:"translateFinalizedTag,omitempty" json:"translateFinalizedTag,omitempty"`
	// EnforceBlockAvailability controls whether per-upstream block availability bounds (upper/lower)
	// are enforced for this method at the network level. When nil or true, enforcement is enabled.
	EnforceBlockAvailability *bool `yaml:"enforceBlockAvailability,omitempty" json:"enforceBlockAvailability,omitempty"`
}

type CachePolicyConfig struct {
	Connector   string               `yaml:"connector" json:"connector"`
	Network     string               `yaml:"network,omitempty" json:"network"`
	Method      string               `yaml:"method,omitempty" json:"method"`
	Params      []interface{}        `yaml:"params,omitempty" json:"params"`
	Finality    DataFinalityState    `yaml:"finality,omitempty" json:"finality" tstype:"DataFinalityState"`
	Empty       CacheEmptyBehavior   `yaml:"empty,omitempty" json:"empty" tstype:"CacheEmptyBehavior"`
	AppliesTo   CachePolicyAppliesTo `yaml:"appliesTo,omitempty" json:"appliesTo" tstype:"'get' | 'set' | 'both'"`
	MinItemSize *string              `yaml:"minItemSize,omitempty" json:"minItemSize" tstype:"ByteSize"`
	MaxItemSize *string              `yaml:"maxItemSize,omitempty" json:"maxItemSize" tstype:"ByteSize"`

	// TTL is either a fixed duration ("2s") or, in object form, derived from the
	// network's estimated block time ({ blockTimeMultiplier: 1, fallback: 2s }).
	// For realtime finality the resolved value is the age limit; the fixed/
	// fallback component is also used as the cache storage expiry. See
	// BlockTimeAdaptiveDuration.
	TTL *BlockTimeAdaptiveDuration `yaml:"ttl,omitempty" json:"ttl,omitempty" tstype:"Duration | BlockTimeAdaptiveDuration"`
}

type ConnectorDriverType string

const (
	DriverMemory     ConnectorDriverType = "memory"
	DriverRedis      ConnectorDriverType = "redis"
	DriverPostgreSQL ConnectorDriverType = "postgresql"
	DriverDynamoDB   ConnectorDriverType = "dynamodb"
	DriverGrpc       ConnectorDriverType = "grpc"
)

type ConnectorConfig struct {
	Id     string              `yaml:"id,omitempty" json:"id"`
	Driver ConnectorDriverType `yaml:"driver" json:"driver" tstype:"TsConnectorDriverType"`
	// Tags label the data source a connector caches, so the `use-upstream`
	// directive can gate which connector is read/written — e.g. a connector
	// fed by a system-transaction node tagged `systx` is only used when the
	// request's selector admits it. Same glob/`!negation` grammar as upstream
	// tags. Untagged connectors are always eligible (a use-upstream pin meant
	// for upstreams must not disable a normal cache).
	Tags            []string                   `yaml:"tags,omitempty" json:"tags,omitempty"`
	Memory          *MemoryConnectorConfig     `yaml:"memory,omitempty" json:"memory"`
	Redis           *RedisConnectorConfig      `yaml:"redis,omitempty" json:"redis"`
	DynamoDB        *DynamoDBConnectorConfig   `yaml:"dynamodb,omitempty" json:"dynamodb"`
	PostgreSQL      *PostgreSQLConnectorConfig `yaml:"postgresql,omitempty" json:"postgresql"`
	Grpc            *GrpcConnectorConfig       `yaml:"grpc,omitempty" json:"grpc"`
	FailsafeForGets []*FailsafeConfig          `yaml:"failsafeForGets,omitempty" json:"failsafeForGets"`
	FailsafeForSets []*FailsafeConfig          `yaml:"failsafeForSets,omitempty" json:"failsafeForSets"`
	Mock            *MockConnectorConfig       `yaml:"-" json:"-"`
}

type GrpcConnectorConfig struct {
	Bootstrap  string            `yaml:"bootstrap,omitempty" json:"bootstrap"`
	Servers    []string          `yaml:"servers,omitempty" json:"servers"`
	Headers    map[string]string `yaml:"headers,omitempty" json:"headers"`
	GetTimeout Duration          `yaml:"getTimeout,omitempty" json:"getTimeout" tstype:"Duration"`

	// NetworkId pins every server in this connector to one network and skips
	// the eth_chainId bootstrap probe.
	//
	// Required for SVM. Solana has no numeric chain id — cluster identity is
	// the genesis hash — and eth_chainId returns Unimplemented, so the probe
	// fails and no client is ever registered. Probing GetGenesisHash instead
	// is not an option either: the BDS reader deliberately does not publish
	// one until it can verify its own, so identity here has to be asserted by
	// configuration rather than discovered.
	//
	// Leave unset for EVM to keep the probe, which also arms the per-request
	// chain-identity assertion that catches an endpoint cross-wired LATER — a
	// static binding cannot.
	NetworkId string `yaml:"networkId,omitempty" json:"networkId"`

	// PoolSize is the number of independent gRPC connections opened to each
	// backing server, selected round-robin per request. Larger values raise the
	// concurrent-stream ceiling and shrink the blast radius of a single wedged
	// connection, at the cost of more open connections per server. When unset
	// (0) a built-in default is used.
	PoolSize int `yaml:"poolSize,omitempty" json:"poolSize"`

	// HealthCheckService is a grpc.health.v1 service name. When set, each
	// connection watches it on every resolved address and sends requests only
	// to addresses reporting SERVING. Empty (default) disables health checking.
	HealthCheckService string `yaml:"healthCheckService,omitempty" json:"healthCheckService"`

	// ForwardUserId attaches the request's resolved user id as outgoing
	// x-erpc-user-id gRPC metadata on every call (unary, streaming, and cache
	// reads), unless grpc.headers pins that key. The id comes from whichever
	// auth strategy resolved the caller (client IP or CIDR under network auth,
	// wallet address under siwe, JWT sub, database user id, secret id) or from
	// trustUserIdHeader. Enable only for trusted internal BDS backends; default
	// false prevents leaking caller identities to third-party providers.
	ForwardUserId bool `yaml:"forwardUserId,omitempty" json:"forwardUserId"`

	// GetHeaders are optional gRPC metadata key/value pairs attached only on
	// cache Get() calls — never on bootstrap eth_chainId probes or background
	// head polls (earliest/latest/finalized). Use for per-read hints (such as
	// memory-only read tiers or cache routing tags) that must not affect chain
	// discovery or head tracking. Keys must be lowercase per gRPC metadata
	// rules; keys pinned in grpc.headers take precedence on collision.
	GetHeaders map[string]string `yaml:"getHeaders,omitempty" json:"getHeaders,omitempty"`
}

type MemoryConnectorConfig struct {
	MaxItems     int    `yaml:"maxItems" json:"maxItems"`
	MaxTotalSize string `yaml:"maxTotalSize" json:"maxTotalSize"`
	EmitMetrics  *bool  `yaml:"emitMetrics,omitempty" json:"emitMetrics,omitempty"`
	// RetainKeysForPurge is derived from admin config so memory cache connectors
	// only pay per-entry key bytes when admin erpc_purgeCache is enabled.
	RetainKeysForPurge bool `yaml:"-" json:"-"`
}

type MockConnectorConfig struct {
	MemoryConnectorConfig
	GetDelay     time.Duration
	SetDelay     time.Duration
	GetErrorRate float64
	SetErrorRate float64
}

type TLSConfig struct {
	Enabled            bool   `yaml:"enabled" json:"enabled"`
	CertFile           string `yaml:"certFile" json:"certFile"`
	KeyFile            string `yaml:"keyFile" json:"keyFile"`
	CAFile             string `yaml:"caFile,omitempty" json:"caFile"`
	InsecureSkipVerify bool   `yaml:"insecureSkipVerify,omitempty" json:"insecureSkipVerify"`
}

type RedisConnectorConfig struct {
	Addr              string              `yaml:"addr,omitempty" json:"addr"`
	Username          string              `yaml:"username,omitempty" json:"username"`
	Password          string              `yaml:"password,omitempty" json:"-"`
	DB                int                 `yaml:"db,omitempty" json:"db"`
	TLS               *TLSConfig          `yaml:"tls,omitempty" json:"tls"`
	ConnPoolSize      int                 `yaml:"connPoolSize,omitempty" json:"connPoolSize"`
	URI               string              `yaml:"uri" json:"uri"`
	InitTimeout       Duration            `yaml:"initTimeout,omitempty" json:"initTimeout" tstype:"Duration"`
	GetTimeout        Duration            `yaml:"getTimeout,omitempty" json:"getTimeout" tstype:"Duration"`
	SetTimeout        Duration            `yaml:"setTimeout,omitempty" json:"setTimeout" tstype:"Duration"`
	LockRetryInterval Duration            `yaml:"lockRetryInterval,omitempty" json:"lockRetryInterval" tstype:"Duration"`
	IAMAuth           *RedisIAMAuthConfig `yaml:"iamAuth,omitempty" json:"iamAuth,omitempty"`
}

func (r *RedisConnectorConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"addr":         r.Addr,
		"username":     r.Username,
		"password":     "REDACTED",
		"db":           r.DB,
		"connPoolSize": r.ConnPoolSize,
		"uri":          util.RedactEndpoint(r.URI),
		"tls":          r.TLS,
		"initTimeout":  r.InitTimeout.String(),
		"getTimeout":   r.GetTimeout.String(),
		"setTimeout":   r.SetTimeout.String(),
		"iamAuth":      r.IAMAuth,
	})
}

func (r *RedisConnectorConfig) MarshalYAML() (interface{}, error) {
	return map[string]interface{}{
		"addr":              r.Addr,
		"username":          r.Username,
		"password":          "REDACTED",
		"db":                r.DB,
		"connPoolSize":      r.ConnPoolSize,
		"uri":               util.RedactEndpoint(r.URI),
		"tls":               r.TLS,
		"initTimeout":       r.InitTimeout.String(),
		"getTimeout":        r.GetTimeout.String(),
		"setTimeout":        r.SetTimeout.String(),
		"lockRetryInterval": r.LockRetryInterval.String(),
		"iamAuth":           r.IAMAuth,
	}, nil
}

type DynamoDBConnectorConfig struct {
	Table             string         `yaml:"table,omitempty" json:"table"`
	Region            string         `yaml:"region,omitempty" json:"region"`
	Endpoint          string         `yaml:"endpoint,omitempty" json:"endpoint"`
	Auth              *AwsAuthConfig `yaml:"auth,omitempty" json:"auth"`
	PartitionKeyName  string         `yaml:"partitionKeyName,omitempty" json:"partitionKeyName"`
	RangeKeyName      string         `yaml:"rangeKeyName,omitempty" json:"rangeKeyName"`
	ReverseIndexName  string         `yaml:"reverseIndexName,omitempty" json:"reverseIndexName"`
	TTLAttributeName  string         `yaml:"ttlAttributeName,omitempty" json:"ttlAttributeName"`
	InitTimeout       Duration       `yaml:"initTimeout,omitempty" json:"initTimeout" tstype:"Duration"`
	GetTimeout        Duration       `yaml:"getTimeout,omitempty" json:"getTimeout" tstype:"Duration"`
	SetTimeout        Duration       `yaml:"setTimeout,omitempty" json:"setTimeout" tstype:"Duration"`
	MaxRetries        int            `yaml:"maxRetries,omitempty" json:"maxRetries"`
	StatePollInterval Duration       `yaml:"statePollInterval,omitempty" json:"statePollInterval" tstype:"Duration"`
	LockRetryInterval Duration       `yaml:"lockRetryInterval,omitempty" json:"lockRetryInterval" tstype:"Duration"`
}

type PostgreSQLConnectorConfig struct {
	ConnectionUri string                   `yaml:"connectionUri" json:"connectionUri"`
	Table         string                   `yaml:"table" json:"table"`
	MinConns      int32                    `yaml:"minConns,omitempty" json:"minConns"`
	MaxConns      int32                    `yaml:"maxConns,omitempty" json:"maxConns"`
	InitTimeout   Duration                 `yaml:"initTimeout,omitempty" json:"initTimeout" tstype:"Duration"`
	GetTimeout    Duration                 `yaml:"getTimeout,omitempty" json:"getTimeout" tstype:"Duration"`
	SetTimeout    Duration                 `yaml:"setTimeout,omitempty" json:"setTimeout" tstype:"Duration"`
	IAMAuth       *PostgreSQLIAMAuthConfig `yaml:"iamAuth,omitempty" json:"iamAuth,omitempty"`
	// SkipSchemaSetup skips all startup DDL (CREATE TABLE/INDEX, column
	// migrations, pg_cron) and the local expired-row cleanup DELETE loop. Set
	// it for connectors whose ConnectionUri targets a read-only replica (e.g.
	// an Aurora global-database secondary): DDL cannot execute there (SQLSTATE
	// 25006) and is not write-forwarded, so the writer-region connector owns
	// the schema and the replica receives it via storage replication.
	SkipSchemaSetup bool `yaml:"skipSchemaSetup,omitempty" json:"skipSchemaSetup"`
}

func (p *PostgreSQLConnectorConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"connectionUri":   util.RedactEndpoint(p.ConnectionUri),
		"table":           p.Table,
		"minConns":        fmt.Sprintf("%d", p.MinConns),
		"maxConns":        fmt.Sprintf("%d", p.MaxConns),
		"initTimeout":     p.InitTimeout.String(),
		"getTimeout":      p.GetTimeout.String(),
		"setTimeout":      p.SetTimeout.String(),
		"iamAuth":         p.IAMAuth,
		"skipSchemaSetup": p.SkipSchemaSetup,
	})
}

func (p *PostgreSQLConnectorConfig) MarshalYAML() (interface{}, error) {
	return map[string]interface{}{
		"connectionUri":   util.RedactEndpoint(p.ConnectionUri),
		"table":           p.Table,
		"minConns":        p.MinConns,
		"maxConns":        p.MaxConns,
		"initTimeout":     p.InitTimeout.String(),
		"getTimeout":      p.GetTimeout.String(),
		"setTimeout":      p.SetTimeout.String(),
		"iamAuth":         p.IAMAuth,
		"skipSchemaSetup": p.SkipSchemaSetup,
	}, nil
}

type AwsAuthConfig struct {
	Mode            string `yaml:"mode" json:"mode" tstype:"'file' | 'env' | 'secret'"` // "file", "env", "secret"
	CredentialsFile string `yaml:"credentialsFile" json:"credentialsFile"`
	Profile         string `yaml:"profile" json:"profile"`
	AccessKeyID     string `yaml:"accessKeyID" json:"accessKeyID"`
	SecretAccessKey string `yaml:"secretAccessKey" json:"secretAccessKey"`
}

func (a *AwsAuthConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"mode":            a.Mode,
		"credentialsFile": a.CredentialsFile,
		"profile":         a.Profile,
		"accessKeyID":     a.AccessKeyID,
		"secretAccessKey": "REDACTED",
	})
}

func (a *AwsAuthConfig) MarshalYAML() (interface{}, error) {
	return map[string]interface{}{
		"mode":            a.Mode,
		"credentialsFile": a.CredentialsFile,
		"profile":         a.Profile,
		"accessKeyID":     a.AccessKeyID,
		"secretAccessKey": "REDACTED",
	}, nil
}

// RedisIAMAuthConfig enables AWS IAM authentication for ElastiCache (Valkey ≥7.2
// or Redis OSS ≥7.0). When enabled, eRPC mints SigV4-presigned auth tokens via
// go-redis's CredentialsProviderContext on every new connection. TLS is required
// (auto-enabled by SetDefaults). For IAM-enabled ElastiCache users, the user
// name and user ID must be identical — supply that single value as UserID.
type RedisIAMAuthConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// CacheName is the ElastiCache replication-group ID.
	// Will be lowercased automatically (AWS lowercases cache names at creation time).
	CacheName string `yaml:"cacheName" json:"cacheName"`
	// Region is optional — derived from AWS_REGION / instance metadata when omitted.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	UserID string `yaml:"userID" json:"userID"`
	// Auth selects the AWS credential source (same shape as DynamoDB's auth).
	// Omit to use the default credential chain (instance role, env vars, …).
	Auth *AwsAuthConfig `yaml:"auth,omitempty" json:"auth,omitempty"`
}

// PostgreSQLIAMAuthConfig enables AWS IAM authentication for RDS PostgreSQL.
// eRPC mints SigV4-presigned tokens via pgxpool.BeforeConnect on each new pool
// connection. SSL is required (auto-enforced via sslmode=require by SetDefaults).
type PostgreSQLIAMAuthConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Endpoint is host:port of the RDS instance. If empty, derived from
	// ConnectionUri at SetDefaults time.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	// Region is optional — derived from AWS_REGION / instance metadata when omitted.
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	// DBUser is the database user mapped to the IAM role (must be granted rds_iam
	// in PostgreSQL). If empty, derived from the user in ConnectionUri.
	DBUser string         `yaml:"dbUser,omitempty" json:"dbUser,omitempty"`
	Auth   *AwsAuthConfig `yaml:"auth,omitempty" json:"auth,omitempty"`
}

type ProjectConfig struct {
	Id               string            `yaml:"id" json:"id"`
	Auth             *AuthConfig       `yaml:"auth,omitempty" json:"auth"`
	CORS             *CORSConfig       `yaml:"cors,omitempty" json:"cors"`
	Providers        []*ProviderConfig `yaml:"providers,omitempty" json:"providers"`
	UpstreamDefaults *UpstreamConfig   `yaml:"upstreamDefaults,omitempty" json:"upstreamDefaults"`
	Upstreams        []*UpstreamConfig `yaml:"upstreams,omitempty" json:"upstreams"`
	NetworkDefaults  *NetworkDefaults  `yaml:"networkDefaults,omitempty" json:"networkDefaults"`
	Networks         []*NetworkConfig  `yaml:"networks,omitempty" json:"networks"`
	RateLimitBudget  string            `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget"`
	// Configure user agent tracking at the project level
	UserAgentMode UserAgentTrackingMode `yaml:"userAgentMode,omitempty" json:"userAgentMode"`
	// TrustUserIdHeader makes erpc read the caller's user identity from
	// X-ERPC-User-Id (see common.HeaderUserId) and optional rate-limit budget ID
	// from X-ERPC-Rate-Limit-Budget (see common.HeaderRateLimitBudget) — but only
	// when no auth strategy resolved a user (auth wins). This is for deployments
	// that authenticate callers in front of erpc (e.g. an API gateway) and want
	// per-user telemetry and budget-scoped request policies (such as
	// getLogsMaxAllowedRange) without erpc performing auth itself. Setting the
	// budget via header does not enable eRPC auth rate limiting unless an auth
	// strategy is configured, and never grants strategy capabilities such as
	// allowClientDirectives. erpc does NOT validate these headers, so enable this
	// ONLY when erpc is reachable solely by a trusted proxy that sets them and
	// strips any client copy. Default false.
	TrustUserIdHeader     bool     `yaml:"trustUserIdHeader,omitempty" json:"trustUserIdHeader"`
	ForwardHeaders        []string `yaml:"forwardHeaders,omitempty" json:"forwardHeaders"`
	AllowClientDirectives *string  `yaml:"allowClientDirectives,omitempty" json:"allowClientDirectives"`
	IgnoreMethods         []string `yaml:"ignoreMethods,omitempty" json:"ignoreMethods"`
	AllowMethods          []string `yaml:"allowMethods,omitempty" json:"allowMethods"`

	// Integrity is the project-wide data-integrity configuration. It applies to
	// all networks; each network may override it with its own integrity block.
	Integrity *IntegrityConfig `yaml:"integrity,omitempty" json:"integrity,omitempty"`

	// ScoreMetricsWindowSize is the tumbling window the per-upstream
	// health tracker uses for its rolling counters (errorRate, p50/p70/
	// p95 latency, throttledRate, misbehaviorRate). At each tick the
	// counters reset and start re-accumulating, so this knob effectively
	// controls how fast a degraded upstream's metrics start reflecting
	// the new reality. Short windows (e.g. 30s) react quickly but give
	// noisier ranking; long windows (5–10m) give stable averages but
	// hide spikes for longer. Defaults to 10m when zero — production
	// systems typically leave it default; the eRPC simulator overrides
	// to 30s so knob changes show up in the UI within seconds.
	ScoreMetricsWindowSize Duration `yaml:"scoreMetricsWindowSize,omitempty" json:"scoreMetricsWindowSize"`

	// LegacyProject captures deprecated project-level scoring / routing
	// keys that used to live directly on ProjectConfig. Consumed by the
	// legacy translator hook in LoadConfig, then cleared. Never serialized.
	LegacyProject *LegacyProjectFields `yaml:"-" json:"-"`
}

// LegacyProjectFields collects the deprecated project-level scoring +
// routing keys. The translator inspects these to synthesize a
// `selectionPolicy.eval` for each network and to emit deprecation
// warnings. All fields are zero-valued for a clean modern config.
//
// `scoreMetricsWindowSize` was previously listed here as inert; it is
// now a first-class field on ProjectConfig (above) — operators
// control the health tracker window directly.
type LegacyProjectFields struct {
	RoutingStrategy        string   `yaml:"routingStrategy,omitempty"`
	ScoreGranularity       string   `yaml:"scoreGranularity,omitempty"`
	ScorePenaltyDecayRate  float64  `yaml:"scorePenaltyDecayRate,omitempty"`
	ScoreSwitchHysteresis  float64  `yaml:"scoreSwitchHysteresis,omitempty"`
	ScoreMinSwitchInterval Duration `yaml:"scoreMinSwitchInterval,omitempty"`
	ScoreMetricsMode       string   `yaml:"scoreMetricsMode,omitempty"`
	ScoreRefreshInterval   Duration `yaml:"scoreRefreshInterval,omitempty"`
}

// UnmarshalYAML captures legacy project-level scoring / routing keys
// alongside the canonical schema. The legacy fields are stashed in
// LegacyProject; the load-time translator hook reads them and
// synthesizes the equivalent selectionPolicy.eval per network.
func (p *ProjectConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type canonicalProjectConfig ProjectConfig
	type shadow struct {
		canonicalProjectConfig `yaml:",inline"`
		LegacyProjectFields    `yaml:",inline"`
	}
	var s shadow
	if err := unmarshal(&s); err != nil {
		return err
	}
	*p = ProjectConfig(s.canonicalProjectConfig)
	if s.LegacyProjectFields != (LegacyProjectFields{}) {
		lf := s.LegacyProjectFields
		p.LegacyProject = &lf
	}
	return nil
}

// UserAgentTrackingMode controls how user agents are recorded for metrics/labels
type UserAgentTrackingMode string

const (
	// UserAgentTrackingModeSimplified lowers cardinality by bucketing common user agents
	UserAgentTrackingModeSimplified UserAgentTrackingMode = "simplified"
	// UserAgentTrackingModeRaw records the user agent string as-is (high cardinality)
	UserAgentTrackingModeRaw UserAgentTrackingMode = "raw"
)

// Removed legacy nested UserAgentConfig; use ProjectConfig.UserAgentMode

type NetworkDefaults struct {
	RateLimitBudget    string                   `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget"`
	Failsafe           []*FailsafeConfig        `yaml:"failsafe,omitempty" json:"failsafe"`
	SelectionPolicy    *SelectionPolicyConfig   `yaml:"selectionPolicy,omitempty" json:"selectionPolicy"`
	DirectiveDefaults  *DirectiveDefaultsConfig `yaml:"directiveDefaults,omitempty" json:"directiveDefaults"`
	Evm                *EvmNetworkConfig        `yaml:"evm,omitempty" json:"evm" tstype:"TsEvmNetworkConfigForDefaults"`
	Svm                *SvmNetworkConfig        `yaml:"svm,omitempty" json:"svm" tstype:"TsSvmNetworkConfigForDefaults"`
	Multiplexing       *bool                    `yaml:"multiplexing,omitempty" json:"multiplexing"`
	CacheKeySuffix     string                   `yaml:"cacheKeySuffix,omitempty" json:"cacheKeySuffix"`
	Failover           *FailoverConfig          `yaml:"failover,omitempty" json:"failover"`
	MaxClientBatchSize *int                     `yaml:"maxClientBatchSize,omitempty" json:"maxClientBatchSize"`
	// MaxResponseBytes caps one upstream JSON-RPC response body in bytes,
	// counted after gzip decompression (0 or unset = unlimited). Reading
	// aborts as soon as the limit is crossed.
	MaxResponseBytes *int64 `yaml:"maxResponseBytes,omitempty" json:"maxResponseBytes"`
}

// FailoverConfig controls per-request escalation to fallback-tier upstreams,
// independent of the selection policy.
type FailoverConfig struct {
	// OnDefaultsExhausted tries upstreams not tagged `tier:fallback` first and
	// advances to the fallback tier within the same request only once every
	// other upstream failed with an error retryable toward the network.
	// Defaults to true when omitted (no-op if no upstream is tagged
	// `tier:fallback`); set to false to disable per-request fallback escape.
	OnDefaultsExhausted *bool `yaml:"onDefaultsExhausted,omitempty" json:"onDefaultsExhausted"`
}

// Enabled reports whether per-request fallback-tier escape is active.
// Defaults to true when unset; explicit false disables it.
func (f *FailoverConfig) Enabled() bool {
	if f == nil || f.OnDefaultsExhausted == nil {
		return true
	}
	return *f.OnDefaultsExhausted
}

// UnmarshalYAML provides backward compatibility for old single failsafe object format
func (n *NetworkDefaults) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Define a type alias to avoid recursion
	type rawNetworkDefaults NetworkDefaults
	raw := (*rawNetworkDefaults)(n)

	// Try unmarshaling normally first
	err := unmarshal(raw)
	if err == nil {
		return nil
	}

	// Save the original error - it might be more informative
	originalErr := err

	// Check if the error is about unknown fields - if so, return it as is
	// This preserves errors like "field maxCount not found in type"
	errStr := err.Error()
	if strings.Contains(errStr, "not found in type") ||
		strings.Contains(errStr, "unknown field") {
		return originalErr
	}

	// If that fails, try the old format with single failsafe object
	type oldNetworkDefaults struct {
		RateLimitBudget    string                   `yaml:"rateLimitBudget,omitempty"`
		Failsafe           *FailsafeConfig          `yaml:"failsafe,omitempty"`
		SelectionPolicy    *SelectionPolicyConfig   `yaml:"selectionPolicy,omitempty"`
		DirectiveDefaults  *DirectiveDefaultsConfig `yaml:"directiveDefaults,omitempty"`
		Evm                *EvmNetworkConfig        `yaml:"evm,omitempty"`
		Svm                *SvmNetworkConfig        `yaml:"svm,omitempty"`
		CacheKeySuffix     string                   `yaml:"cacheKeySuffix,omitempty"`
		Failover           *FailoverConfig          `yaml:"failover,omitempty"`
		MaxClientBatchSize *int                     `yaml:"maxClientBatchSize,omitempty"`
		MaxResponseBytes   *int64                   `yaml:"maxResponseBytes,omitempty"`
	}

	var old oldNetworkDefaults
	if err := unmarshal(&old); err != nil {
		// If both formats fail, return the original error as it's likely more informative
		// about the actual problem (like invalid field names)
		return originalErr
	}

	// Convert old format to new format
	n.RateLimitBudget = old.RateLimitBudget
	n.CacheKeySuffix = old.CacheKeySuffix
	n.SelectionPolicy = old.SelectionPolicy
	n.DirectiveDefaults = old.DirectiveDefaults
	n.Evm = old.Evm
	n.Svm = old.Svm
	n.Failover = old.Failover
	n.MaxClientBatchSize = old.MaxClientBatchSize
	n.MaxResponseBytes = old.MaxResponseBytes

	if old.Failsafe != nil {
		// Ensure MatchMethod has a default value for backward compatibility
		if old.Failsafe.MatchMethod == "" {
			old.Failsafe.MatchMethod = "*"
		}
		n.Failsafe = []*FailsafeConfig{old.Failsafe}
	}

	return nil
}

type CORSConfig struct {
	AllowedOrigins   []string `yaml:"allowedOrigins" json:"allowedOrigins"`
	AllowedMethods   []string `yaml:"allowedMethods" json:"allowedMethods"`
	AllowedHeaders   []string `yaml:"allowedHeaders" json:"allowedHeaders"`
	ExposedHeaders   []string `yaml:"exposedHeaders" json:"exposedHeaders"`
	AllowCredentials *bool    `yaml:"allowCredentials" json:"allowCredentials"`
	MaxAge           int      `yaml:"maxAge" json:"maxAge"`
}

type VendorSettings map[string]interface{}

// CreditUnits extracts the `creditUnits` override dictionary from vendor
// settings (`providers[].settings.creditUnits`): JSON-RPC method → credit
// units, with "*" as the vendor's fallback for unlisted methods. YAML
// decodes numbers as int or float64 — both normalize to int64. Nil when
// absent or empty.
func (s VendorSettings) CreditUnits() map[string]int64 {
	raw, ok := s["creditUnits"].(map[string]interface{})
	if !ok {
		return nil
	}
	out := make(map[string]int64, len(raw))
	for method, v := range raw {
		switch n := v.(type) {
		case int:
			out[method] = int64(n)
		case int64:
			out[method] = n
		case float64:
			out[method] = int64(n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type ProviderConfig struct {
	Id                 string                     `yaml:"id,omitempty" json:"id"`
	Vendor             string                     `yaml:"vendor" json:"vendor"`
	Settings           VendorSettings             `yaml:"settings,omitempty" json:"settings"`
	OnlyNetworks       []string                   `yaml:"onlyNetworks,omitempty" json:"onlyNetworks"`
	IgnoreNetworks     []string                   `yaml:"ignoreNetworks,omitempty" json:"ignoreNetworks"`
	UpstreamIdTemplate string                     `yaml:"upstreamIdTemplate,omitempty" json:"upstreamIdTemplate"`
	Overrides          map[string]*UpstreamConfig `yaml:"overrides,omitempty" json:"overrides"`
}

func (p *ProviderConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{
		"id":                 p.Id,
		"vendor":             p.Vendor,
		"settings":           "REDACTED",
		"onlyNetworks":       p.OnlyNetworks,
		"upstreamIdTemplate": p.UpstreamIdTemplate,
		"overrides":          p.Overrides,
	})
}

func (p *ProviderConfig) MarshalYAML() (interface{}, error) {
	return map[string]interface{}{
		"id":                 p.Id,
		"vendor":             p.Vendor,
		"settings":           "REDACTED",
		"onlyNetworks":       p.OnlyNetworks,
		"ignoreNetworks":     p.IgnoreNetworks,
		"upstreamIdTemplate": p.UpstreamIdTemplate,
		"overrides":          p.Overrides,
	}, nil
}

// TagTierFallback marks an upstream as part of the fallback tier, used only
// when the other upstreams are unavailable.
const TagTierFallback = "tier:fallback"

// RateLimitCountMode selects the accounting unit an upstream's rate-limit
// budget charges per call.
type RateLimitCountMode string

const (
	// RateLimitCountModeRequest (default) charges a flat 1 hit per call,
	// regardless of method — the historical eRPC behavior.
	RateLimitCountModeRequest RateLimitCountMode = "request"
	// RateLimitCountModeCredit charges the request's resolved vendor
	// credit-unit cost (the same table used for cost accounting), so a
	// heavy eth_getLogs consumes more budget than a cheap eth_blockNumber.
	// The pre-flight table estimate is used (the real cost is not known
	// until after the call); a 0-CU method consumes nothing.
	RateLimitCountModeCredit RateLimitCountMode = "credit"
)

type UpstreamConfig struct {
	Id   string       `yaml:"id,omitempty" json:"id"`
	Type UpstreamType `yaml:"type,omitempty" json:"type" tstype:"TsUpstreamType"`
	// Tags is the single canonical user-applied label set. Convention is
	// `<dimension>:<value>` so a single upstream can carry orthogonal labels:
	//
	//   tags:
	//     - tier:main               # used by .preferTag for tiering
	//     - region:us-east          # used by .spreadAcrossTags('region:')
	//     - sequencer:op-base       # shared-fate label
	//
	// Bare strings (no prefix) work too. Patterns supported by every
	// stdlib tag method: glob (`*`, `?`) and `!negation`.
	//
	// Tier convention: `tier:fallback` declares a fallback-tier upstream
	// (matches the long-standing eRPC convention; the default policy
	// looks for `!tier:fallback` as the primary tier).
	//
	// The legacy `group: X` / `cohort: Y` YAML keys are accepted at
	// load time only — UnmarshalYAML rewrites them as `tier:X` /
	// `cohort:Y` tags and forgets them. There is no Go-level Group or
	// Cohort field; programmatic code uses Tags directly.
	Tags []string `yaml:"tags,omitempty" json:"tags,omitempty"`

	VendorName                   string                   `yaml:"vendorName,omitempty" json:"vendorName"`
	Endpoint                     string                   `yaml:"endpoint,omitempty" json:"endpoint"`
	Evm                          *EvmUpstreamConfig       `yaml:"evm,omitempty" json:"evm"`
	Svm                          *SvmUpstreamConfig       `yaml:"svm,omitempty" json:"svm"`
	JsonRpc                      *JsonRpcUpstreamConfig   `yaml:"jsonRpc,omitempty" json:"jsonRpc"`
	Grpc                         *GrpcUpstreamConfig      `yaml:"grpc,omitempty" json:"grpc"`
	IgnoreMethods                []string                 `yaml:"ignoreMethods,omitempty" json:"ignoreMethods"`
	AllowMethods                 []string                 `yaml:"allowMethods,omitempty" json:"allowMethods"`
	AutoIgnoreUnsupportedMethods *bool                    `yaml:"autoIgnoreUnsupportedMethods,omitempty" json:"autoIgnoreUnsupportedMethods"`
	Failsafe                     []*FailsafeConfig        `yaml:"failsafe,omitempty" json:"failsafe"`
	RateLimitBudget              string                   `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget"`
	RateLimitAutoTune            *RateLimitAutoTuneConfig `yaml:"rateLimitAutoTune,omitempty" json:"rateLimitAutoTune"`
	// RateLimitCountMode selects how this upstream's rate-limit budget
	// counts a call: "request" (default) charges 1 hit, "credit" charges the
	// request's resolved vendor credit-unit cost. Empty resolves to
	// "request". Applies to the upstream-level budget only.
	RateLimitCountMode RateLimitCountMode `yaml:"rateLimitCountMode,omitempty" json:"rateLimitCountMode,omitempty"`
	// CreditUnits overrides the vendor's built-in per-method credit table
	// (CreditUnitsProvider) for this upstream, merged per method over the
	// vendor defaults ("*" = fallback for unlisted methods). Normally set
	// once per provider via `providers[].settings.creditUnits`, which is
	// copied onto every upstream the provider generates.
	CreditUnits map[string]int64 `yaml:"creditUnits,omitempty" json:"creditUnits,omitempty"`
	// CreditAllowance is the prepaid credit allowance of the vendor account
	// this upstream bills to. When set and the vendor reports account usage
	// (common.CreditUsageProvider), the selection policy sees `u.creditPace`:
	// credits used this billing period over the allowance pro-rated to when
	// the vendor's count is complete (common.CreditUsage.CountedThrough).
	CreditAllowance *CreditAllowanceConfig `yaml:"creditAllowance,omitempty" json:"creditAllowance,omitempty"`
	Shadow          *ShadowUpstreamConfig  `yaml:"shadow,omitempty" json:"shadow"`

	// Routing holds per-upstream routing hints consumed by the selection
	// policy. `scoreMultipliers` bias this upstream's rank inside
	// `sortByScore` (see SelectionPolicyConfig): the engine resolves the
	// matching entry for each (network, method, finality) tick and exposes
	// the resulting weight map to the eval function as `u.scoreMultipliers`.
	// When the upstream omits its own `routing` block, `ApplyDefaults`
	// inherits the project-level `upstreamDefaults.routing` (all-or-nothing,
	// matching the Tags inheritance pattern).
	Routing *UpstreamRoutingConfig `yaml:"routing,omitempty" json:"routing,omitempty"`
}

// UpstreamRoutingConfig holds per-upstream routing hints. Today this is
// the home of `scoreMultipliers` (per-upstream weight overrides folded
// into `sortByScore`) and `probe` (per-upstream opt-out for the
// selection policy's `probeExcluded` shadow-mirror traffic).
type UpstreamRoutingConfig struct {
	// ScoreMultipliers biases this upstream's rank. Each entry is a
	// matcher (network/method/finality) plus weight overrides; the engine
	// resolves the first matching entry per tick and hands it to the eval
	// function as `u.scoreMultipliers`. `sortByScore` merges it over the
	// base weights by default (see its `multipliers` option).
	ScoreMultipliers []*ScoreMultiplierConfig `yaml:"scoreMultipliers,omitempty" json:"scoreMultipliers,omitempty"`
	// ScoreLatencyQuantile selects which response-time quantile feeds the
	// score (e.g. 0.9 → p90). When unset, the policy's own
	// `sortByScore({ latencyQuantile })` (default p70) applies.
	ScoreLatencyQuantile float64 `yaml:"scoreLatencyQuantile,omitempty" json:"scoreLatencyQuantile,omitempty"`
	// Probe gates whether the selection policy's `probeExcluded` step
	// may shadow-mirror real requests to THIS upstream when it's
	// currently in the excluded set. `"on"` (default) opts in; `"off"`
	// disables probing entirely — the upstream stays excluded
	// permanently once predicates trip until an operator intervenes
	// (manual cordon/uncordon, or until the predicate stops matching
	// via state-poller-driven structural metrics like head lag). Use
	// `"off"` for pay-per-call vendors where shadow traffic eats quota.
	Probe ProbeMode `yaml:"probe,omitempty" json:"probe,omitempty" tstype:"ProbeMode | \"on\" | \"off\""`
}

// ProbeMode is the per-upstream `routing.probe` enum.
type ProbeMode string

const (
	// ProbeModeOn — default. The selection policy may mirror sampled
	// real requests to this upstream while it's excluded so it
	// accumulates fresh tracker samples for natural re-admission.
	ProbeModeOn ProbeMode = "on"
	// ProbeModeOff — never mirror. Upstream stays excluded after
	// predicates trip; only structural signals (head lag, etc.) can
	// drive re-admission.
	ProbeModeOff ProbeMode = "off"
)

// ScoreMultiplierConfig is one per-upstream weight override. The matcher
// fields (network/method/finality) scope the entry — leave them empty (or
// `"*"`) for an entry that applies to every request. Weight fields are
// pointers so "unset" is distinct from "zero": an unset weight inherits
// from the policy's base weights (merge mode), a zero weight removes that
// metric's contribution. `overall` scales the upstream's FINAL score — a
// preference dial where >1 prefers this upstream and <1 avoids it.
type ScoreMultiplierConfig struct {
	Network         string              `yaml:"network,omitempty" json:"network,omitempty"`
	Method          string              `yaml:"method,omitempty" json:"method,omitempty"`
	Finality        []DataFinalityState `yaml:"finality,omitempty" json:"finality,omitempty" tstype:"DataFinalityState[]"`
	Overall         *float64            `yaml:"overall,omitempty" json:"overall,omitempty"`
	ErrorRate       *float64            `yaml:"errorRate,omitempty" json:"errorRate,omitempty"`
	RespLatency     *float64            `yaml:"respLatency,omitempty" json:"respLatency,omitempty"`
	ThrottledRate   *float64            `yaml:"throttledRate,omitempty" json:"throttledRate,omitempty"`
	BlockHeadLag    *float64            `yaml:"blockHeadLag,omitempty" json:"blockHeadLag,omitempty"`
	FinalizationLag *float64            `yaml:"finalizationLag,omitempty" json:"finalizationLag,omitempty"`
	Misbehaviors    *float64            `yaml:"misbehaviors,omitempty" json:"misbehaviors,omitempty"`
	// TotalRequests is accepted for backward compatibility but no longer
	// influences scoring (the score is computed from rolling-window rates,
	// not absolute request counts).
	TotalRequests *float64 `yaml:"totalRequests,omitempty" json:"totalRequests,omitempty"`
}

// UnmarshalYAML accepts the current canonical schema, plus three legacy
// shapes for backward compatibility at load time only:
//
//  1. `failsafe:` as a single object (pre-list shape).
//  2. `group:` / `cohort:` keys at the top level — rewritten as
//     `tier:<value>` / `cohort:<value>` entries in `tags`.
//
// The `routing:` block (`scoreMultipliers`, `scoreLatencyQuantile`) is a
// first-class field (`u.Routing`) — it parses straight through the
// canonical schema and survives to runtime; the `group`/`cohort` keys are
// the only load-time-only rewrites left here.
func (u *UpstreamConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Strict-schema shadow: inlines the canonical config and adds the
	// deprecated yaml-only keys. yaml v3 ignores `json:"-"` so this is safe.
	type canonicalUpstreamConfig UpstreamConfig
	type shadow struct {
		canonicalUpstreamConfig `yaml:",inline"`
		Group                   string `yaml:"group,omitempty"`
		Cohort                  string `yaml:"cohort,omitempty"`
	}

	var s shadow
	err := unmarshal(&s)
	if err == nil {
		*u = UpstreamConfig(s.canonicalUpstreamConfig)
		mergeLegacyLabelKeysIntoTags(u, s.Group, s.Cohort)
		return nil
	}

	originalErr := err
	errStr := err.Error()
	// Unknown-field errors are real schema bugs; surface them as-is.
	if strings.Contains(errStr, "not found in type") ||
		strings.Contains(errStr, "unknown field") {
		return originalErr
	}

	// Legacy shape: `failsafe:` as a single object instead of a list.
	type oldShadow struct {
		Id                           string                   `yaml:"id,omitempty"`
		Type                         UpstreamType             `yaml:"type,omitempty"`
		Tags                         []string                 `yaml:"tags,omitempty"`
		Group                        string                   `yaml:"group,omitempty"`
		Cohort                       string                   `yaml:"cohort,omitempty"`
		Routing                      *UpstreamRoutingConfig   `yaml:"routing,omitempty"`
		VendorName                   string                   `yaml:"vendorName,omitempty"`
		Endpoint                     string                   `yaml:"endpoint,omitempty"`
		Evm                          *EvmUpstreamConfig       `yaml:"evm,omitempty"`
		Svm                          *SvmUpstreamConfig       `yaml:"svm,omitempty"`
		JsonRpc                      *JsonRpcUpstreamConfig   `yaml:"jsonRpc,omitempty"`
		Grpc                         *GrpcUpstreamConfig      `yaml:"grpc,omitempty"`
		IgnoreMethods                []string                 `yaml:"ignoreMethods,omitempty"`
		AllowMethods                 []string                 `yaml:"allowMethods,omitempty"`
		AutoIgnoreUnsupportedMethods *bool                    `yaml:"autoIgnoreUnsupportedMethods,omitempty"`
		Failsafe                     *FailsafeConfig          `yaml:"failsafe,omitempty"`
		RateLimitBudget              string                   `yaml:"rateLimitBudget,omitempty"`
		RateLimitAutoTune            *RateLimitAutoTuneConfig `yaml:"rateLimitAutoTune,omitempty"`
		Shadow                       *ShadowUpstreamConfig    `yaml:"shadow,omitempty"`
	}

	var old oldShadow
	if err := unmarshal(&old); err != nil {
		return originalErr
	}

	u.Id = old.Id
	u.Type = old.Type
	u.Tags = old.Tags
	u.VendorName = old.VendorName
	u.Endpoint = old.Endpoint
	u.Evm = old.Evm
	u.Svm = old.Svm
	u.JsonRpc = old.JsonRpc
	u.Grpc = old.Grpc
	u.IgnoreMethods = old.IgnoreMethods
	u.AllowMethods = old.AllowMethods
	u.AutoIgnoreUnsupportedMethods = old.AutoIgnoreUnsupportedMethods
	u.RateLimitBudget = old.RateLimitBudget
	u.RateLimitAutoTune = old.RateLimitAutoTune
	u.Shadow = old.Shadow

	if old.Failsafe != nil {
		if old.Failsafe.MatchMethod == "" {
			old.Failsafe.MatchMethod = "*"
		}
		u.Failsafe = []*FailsafeConfig{old.Failsafe}
	}

	mergeLegacyLabelKeysIntoTags(u, old.Group, old.Cohort)
	if old.Routing != nil {
		u.Routing = old.Routing
	}
	return nil
}

// HasTag returns true if `u.Tags` contains the given exact tag. For
// glob / prefix matching, do it at the call site or in JS via `byTag`.
func (u *UpstreamConfig) HasTag(tag string) bool {
	for _, t := range u.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// mergeLegacyLabelKeysIntoTags appends `tier:<group>` / `cohort:<cohort>`
// to u.Tags for the deprecated yaml-only keys, deduplicating against
// what's already there. Called once from UnmarshalYAML; not exported.
func mergeLegacyLabelKeysIntoTags(u *UpstreamConfig, group, cohort string) {
	has := func(tag string) bool {
		for _, t := range u.Tags {
			if t == tag {
				return true
			}
		}
		return false
	}
	if group != "" {
		if t := "tier:" + group; !has(t) {
			u.Tags = append(u.Tags, t)
		}
	}
	if cohort != "" {
		if t := "cohort:" + cohort; !has(t) {
			u.Tags = append(u.Tags, t)
		}
	}
}

func (c *UpstreamConfig) Copy() *UpstreamConfig {
	if c == nil {
		return nil
	}

	copied := &UpstreamConfig{}
	*copied = *c

	if c.Evm != nil {
		copied.Evm = c.Evm.Copy()
	}
	if c.Svm != nil {
		copied.Svm = c.Svm.Copy()
	}
	if c.Failsafe != nil {
		copied.Failsafe = make([]*FailsafeConfig, len(c.Failsafe))
		for i, failsafe := range c.Failsafe {
			copied.Failsafe[i] = failsafe.Copy()
		}
	}
	if c.JsonRpc != nil {
		copied.JsonRpc = c.JsonRpc.Copy()
	}
	if c.Grpc != nil {
		copied.Grpc = c.Grpc.Copy()
	}
	if c.RateLimitAutoTune != nil {
		copied.RateLimitAutoTune = c.RateLimitAutoTune.Copy()
	}
	copied.CreditAllowance = c.CreditAllowance.Copy()

	if c.IgnoreMethods != nil {
		copied.IgnoreMethods = make([]string, len(c.IgnoreMethods))
		copy(copied.IgnoreMethods, c.IgnoreMethods)
	}

	if c.AllowMethods != nil {
		copied.AllowMethods = make([]string, len(c.AllowMethods))
		copy(copied.AllowMethods, c.AllowMethods)
	}

	return copied
}

type ShadowUpstreamConfig struct {
	Enabled      bool                `yaml:"enabled" json:"enabled"`
	SampleRate   *float64            `yaml:"sampleRate,omitempty" json:"sampleRate,omitempty"`
	IgnoreFields map[string][]string `yaml:"ignoreFields,omitempty" json:"ignoreFields"`
	// PinBlockTag rewrites a "latest" block selector (stated or omitted) of a state read in the
	// mirrored copy to the block the primary was sent: its response's own block number when it
	// carries one, else the request's Latest, or the serving upstream's own head when the tag
	// reached it as is. Without it the shadow executes the tag at its OWN head wall-clock-later
	// than the primary did, so any read of volatile state (pool reserves, oracle prices — most
	// visibly large multicalls) diverges by construction and reports a mismatch that says nothing
	// about correctness. Default false: the shadow is sent the primary's params as they are.
	PinBlockTag bool `yaml:"pinBlockTag,omitempty" json:"pinBlockTag,omitempty"`
	// TxBroadcasts also sends this shadow each transaction broadcast (EVM eth_sendRawTransaction,
	// Solana sendTransaction / sendRawTransaction) the client made once the primary returned a
	// successful result (no primary error and no JSON-RPC error) and the shadow matches any
	// explicit UseUpstream selector on the request, with the shadow's answer never reaching the
	// client. It suits a destination whose acceptance proves nothing, such as a block builder
	// that acknowledges transactions it can never include: joined to the network, it would answer
	// first and hide every real rejection.
	// Default false: broadcasts are never mirrored.
	TxBroadcasts bool `yaml:"txBroadcasts,omitempty" json:"txBroadcasts,omitempty"`
}

// Deprecated: UpstreamIntegrityConfig is a non-functional legacy stub (never
// read at runtime). Configure data integrity via the network `integrity` block.
// Retained only so existing YAML still parses.
type UpstreamIntegrityConfig struct {
	EthGetBlockReceipts *UpstreamIntegrityEthGetBlockReceiptsConfig `yaml:"eth_getBlockReceipts,omitempty" json:"eth_getBlockReceipts"`
}

func (c *UpstreamIntegrityConfig) Copy() *UpstreamIntegrityConfig {
	if c == nil {
		return nil
	}

	copied := &UpstreamIntegrityConfig{}

	if c.EthGetBlockReceipts != nil {
		copied.EthGetBlockReceipts = c.EthGetBlockReceipts.Copy()
	}

	return copied
}

type UpstreamIntegrityEthGetBlockReceiptsConfig struct {
	Enabled                       bool  `yaml:"enabled,omitempty" json:"enabled"`
	CheckLogIndexStrictIncrements *bool `yaml:"checkLogIndexStrictIncrements,omitempty" json:"checkLogIndexStrictIncrements"`
	CheckLogsBloom                *bool `yaml:"checkLogsBloom,omitempty" json:"checkLogsBloom"`
}

func (c *UpstreamIntegrityEthGetBlockReceiptsConfig) Copy() *UpstreamIntegrityEthGetBlockReceiptsConfig {
	if c == nil {
		return nil
	}

	copyCfg := &UpstreamIntegrityEthGetBlockReceiptsConfig{
		Enabled: c.Enabled,
	}

	if c.CheckLogIndexStrictIncrements != nil {
		val := *c.CheckLogIndexStrictIncrements
		copyCfg.CheckLogIndexStrictIncrements = &val
	}
	if c.CheckLogsBloom != nil {
		val := *c.CheckLogsBloom
		copyCfg.CheckLogsBloom = &val
	}

	return copyCfg
}

func (u *UpstreamConfig) MarshalJSON() ([]byte, error) {
	type UJAlias UpstreamConfig
	return sonic.Marshal(&struct {
		Endpoint string `json:"endpoint"`
		*UJAlias
	}{
		Endpoint: util.RedactEndpoint(u.Endpoint),
		UJAlias:  (*UJAlias)(u),
	})
}

func (u *UpstreamConfig) MarshalYAML() (interface{}, error) {
	type UYAlias UpstreamConfig
	cp := *u
	cp.Endpoint = util.RedactEndpoint(u.Endpoint)
	return (*UYAlias)(&cp), nil
}

// CreditAllowanceConfig is a vendor account's prepaid credit allowance per
// billing period. ApiKey is the account's admin key; the vendor uses it to
// read account-wide usage, calls from outside eRPC included.
type CreditAllowanceConfig struct {
	Credits int64  `yaml:"credits" json:"credits"`
	ApiKey  string `yaml:"apiKey" json:"apiKey"`
}

func (c *CreditAllowanceConfig) Copy() *CreditAllowanceConfig {
	if c == nil {
		return nil
	}
	copied := *c
	return &copied
}

func (c CreditAllowanceConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]interface{}{"credits": c.Credits, "apiKey": "REDACTED"})
}

func (c CreditAllowanceConfig) MarshalYAML() (interface{}, error) {
	return map[string]interface{}{"credits": c.Credits, "apiKey": "REDACTED"}, nil
}

type RateLimitAutoTuneConfig struct {
	Enabled            *bool    `yaml:"enabled" json:"enabled"`
	AdjustmentPeriod   Duration `yaml:"adjustmentPeriod" json:"adjustmentPeriod" tstype:"Duration"`
	ErrorRateThreshold float64  `yaml:"errorRateThreshold" json:"errorRateThreshold"`
	IncreaseFactor     float64  `yaml:"increaseFactor" json:"increaseFactor"`
	DecreaseFactor     float64  `yaml:"decreaseFactor" json:"decreaseFactor"`
	MinBudget          int      `yaml:"minBudget" json:"minBudget"`
	MaxBudget          int      `yaml:"maxBudget" json:"maxBudget"`
}

func (c *RateLimitAutoTuneConfig) Copy() *RateLimitAutoTuneConfig {
	if c == nil {
		return nil
	}

	copied := &RateLimitAutoTuneConfig{}
	*copied = *c

	return copied
}

type JsonRpcUpstreamConfig struct {
	SupportsBatch *bool             `yaml:"supportsBatch,omitempty" json:"supportsBatch"`
	BatchMaxSize  int               `yaml:"batchMaxSize,omitempty" json:"batchMaxSize"`
	BatchMaxWait  Duration          `yaml:"batchMaxWait,omitempty" json:"batchMaxWait" tstype:"Duration"`
	EnableGzip    *bool             `yaml:"enableGzip,omitempty" json:"enableGzip"`
	Headers       map[string]string `yaml:"headers,omitempty" json:"headers"`
	ProxyPool     string            `yaml:"proxyPool,omitempty" json:"proxyPool"`
}

func (c *JsonRpcUpstreamConfig) Copy() *JsonRpcUpstreamConfig {
	if c == nil {
		return nil
	}

	copied := &JsonRpcUpstreamConfig{}
	*copied = *c

	if c.Headers != nil {
		maps.Copy(copied.Headers, c.Headers)
	}

	return copied
}

// GrpcUpstreamConfig tunes a gRPC (grpc:// / grpc+bds:// / grpcs://) upstream. It is the
// gRPC analogue of JsonRpcUpstreamConfig: JsonRpc holds JSON-RPC/HTTP-specific
// knobs, this holds gRPC-specific ones. Headers are applied as gRPC metadata on
// every outbound request (e.g. an edge-api auth key: authorization: Bearer ...).
type GrpcUpstreamConfig struct {
	Headers map[string]string `yaml:"headers,omitempty" json:"headers"`

	// PoolSize is the number of independent gRPC connections opened to this
	// upstream, selected round-robin per request. See GrpcConnectorConfig.PoolSize.
	// When unset (0) a built-in default is used.
	PoolSize int `yaml:"poolSize,omitempty" json:"poolSize"`

	// HealthCheckService: see GrpcConnectorConfig.HealthCheckService.
	HealthCheckService string `yaml:"healthCheckService,omitempty" json:"healthCheckService"`

	// ForwardUserId: see GrpcConnectorConfig.ForwardUserId.
	ForwardUserId bool `yaml:"forwardUserId,omitempty" json:"forwardUserId"`
}

func (c *GrpcUpstreamConfig) Copy() *GrpcUpstreamConfig {
	if c == nil {
		return nil
	}

	copied := &GrpcUpstreamConfig{}
	*copied = *c

	if c.Headers != nil {
		copied.Headers = make(map[string]string, len(c.Headers))
		maps.Copy(copied.Headers, c.Headers)
	}

	return copied
}

type EvmUpstreamConfig struct {
	ChainId             int64    `yaml:"chainId" json:"chainId"`
	StatePollerInterval Duration `yaml:"statePollerInterval,omitempty" json:"statePollerInterval" tstype:"Duration"`
	// StatePollerDebounce overrides the debounce interval for the state poller.
	// When 0 (default), the interval is dynamically inferred from the chain's
	// observed block time; until that is known, the network-level
	// FallbackStatePollerDebounce when set, else 0.7s (the 1s cold block
	// time × dynamicBlockTimeDebounceMultiplier).
	StatePollerDebounce Duration `yaml:"statePollerDebounce,omitempty" json:"statePollerDebounce" tstype:"Duration"`
	// FinalizedPollerDebounce sets a minimum spacing (floor) between finalized
	// block polls for this upstream, for chains whose finality takes minutes. The
	// floor is min(finalizedPollerDebounce, a third of the chain time from the
	// upstream's finalized block to the network head), so a stored finalized block
	// is polled again once it is half as old as the chain's own finality delay: a
	// fast-finality chain stays fresh under any value. While the head or the
	// finalized block is unknown there is no floor. Precedence depends on the
	// path:
	//   - Periodic polls (PollFinalizedBlockNumber): max(regular finalized debounce,
	//     floor, head backoff while benched and idle), so a longer
	//     statePollerDebounce, finalizedDebounceDepthMultiplier-derived debounce, or
	//     head backoff still wins.
	//   - On-demand finalized refreshes (RefreshFinalized with maxAge <= 0):
	//     max(pollCadence, floor).
	//   - Step-round finalized refreshes (RefreshFinalized with positive maxAge):
	//     max(caller maxAge, floor); depth-derived debounce and head backoff are
	//     not applied on demand refreshes.
	// When 0 (default), finalized polls keep their existing behavior on every path.
	FinalizedPollerDebounce Duration `yaml:"finalizedPollerDebounce,omitempty" json:"finalizedPollerDebounce" tstype:"Duration"`
	// StrictStatePollerInterval enforces StatePollerInterval as a hard budget
	// ceiling for block clock head fetches on this upstream. When true, the
	// block clock will not borrow fetches from this upstream ahead of its
	// StatePollerInterval budget even when no other voter has budget left;
	// non-strict voters take those fetches first, and if every voter is strict
	// the clock sleeps until the soonest interval budget refreshes. Nil or
	// false (default) keeps existing behavior.
	StrictStatePollerInterval          *bool                       `yaml:"strictStatePollerInterval,omitempty" json:"strictStatePollerInterval,omitempty"`
	BlockAvailability                  *EvmBlockAvailabilityConfig `yaml:"blockAvailability,omitempty" json:"blockAvailability"`
	GetLogsAutoSplittingRangeThreshold int64                       `yaml:"getLogsAutoSplittingRangeThreshold,omitempty" json:"getLogsAutoSplittingRangeThreshold"`
	// TraceFilterAutoSplittingRangeThreshold proactively splits trace_filter and
	// arbtrace_filter requests whose block range exceeds this value into contiguous
	// sub-requests executed concurrently and merged before returning. Zero disables
	// the feature.
	TraceFilterAutoSplittingRangeThreshold int64 `yaml:"traceFilterAutoSplittingRangeThreshold,omitempty" json:"traceFilterAutoSplittingRangeThreshold"`
	SkipWhenSyncing                        *bool `yaml:"skipWhenSyncing,omitempty" json:"skipWhenSyncing"`
	// SkipSyncingCheck disables eth_syncing polling for this upstream, treating it as always synced.
	// Use for nodes that always return a syncing object (e.g. Pharos/Antora) where the response is
	// misleading and causes circuit breaker false positives.
	SkipSyncingCheck *bool `yaml:"skipSyncingCheck,omitempty" json:"skipSyncingCheck"`
	// SkipStatePoller stops every request eRPC sends this upstream on its
	// own (latest/finalized/eth_syncing polls, earliest-block probes, block
	// clock head asks, selection-policy shadow probes), e.g. a fallback that
	// bills every request or a send-only endpoint. The upstream then has no
	// known block and casts no head vote; block-availability treats it as
	// unknown, so it stays selectable. Heads pushed by a WebSocket
	// subscription are still accepted.
	SkipStatePoller *bool `yaml:"skipStatePoller,omitempty" json:"skipStatePoller"`
	// HeadLagToleranceBlocks lets the block-availability gate send requests pinned up to N blocks
	// ABOVE this upstream's observed head instead of rerouting them as stale. Useful for upstreams
	// that follow the chain tightly but become able to serve a new block a moment after it is
	// announced elsewhere (they hold or briefly wait for the block internally): with a hard
	// head comparison every request pinned at head+1 in that moment is rerouted even though the
	// upstream would have answered it. 0 (default) keeps the exact head comparison.
	HeadLagToleranceBlocks int64 `yaml:"headLagToleranceBlocks,omitempty" json:"headLagToleranceBlocks"`
	// PinLatestTag sends this upstream the network head as a concrete block number wherever a
	// state call (eth_call, eth_getBalance, ...) asks for "latest" or omits the block, and skips the
	// upstream when its blockAvailability upper bound is below that head or the head is unknown.
	// For an upstream whose own head lags the network: it answers only blocks it holds, and a block
	// it lacks fails as missing data so the next upstream answers, instead of an older "latest".
	// Never a request whose tag reaches upstreams as is (translateLatestTag: false, skip-interpolation).
	PinLatestTag *bool `yaml:"pinLatestTag,omitempty" json:"pinLatestTag"`
	// SubscriptionSource sets when this ws/wss upstream pushes newHeads to
	// the chain tracker: off, onDemand (while a client tap needs every
	// block: eth_subscribe newHeads or logs, a gRPC block stream; it stops
	// 60s after the last one ends) or always (from network init). Anything
	// but off on another endpoint is refused at load: the block clock
	// fetches every upstream's head. Unset: onDemand for ws/wss endpoints,
	// off otherwise.
	SubscriptionSource SubscriptionSourceMode `yaml:"subscriptionSource,omitempty" json:"subscriptionSource"`
	// Deprecated: never read at runtime. Configure data integrity via the network
	// `integrity` block instead. Retained only so existing YAML still parses.
	DeprecatedIntegrity *UpstreamIntegrityConfig `yaml:"integrity,omitempty" json:"integrity"`

	// @deprecated: use blockAvailability bounds instead; kept for config back-compat only
	NodeType EvmNodeType `yaml:"nodeType,omitempty" json:"nodeType"`
	// @deprecated: should be removed in a future release
	MaxAvailableRecentBlocks int64 `yaml:"maxAvailableRecentBlocks,omitempty" json:"maxAvailableRecentBlocks"`
	// @deprecated: should be removed in a future release
	DeprecatedGetLogsMaxAllowedRange int64 `yaml:"getLogsMaxAllowedRange,omitempty" json:"-"`
	// @deprecated: should be removed in a future release
	DeprecatedGetLogsMaxAllowedAddresses int64 `yaml:"getLogsMaxAllowedAddresses,omitempty" json:"-"`
	// @deprecated: should be removed in a future release
	DeprecatedGetLogsMaxAllowedTopics int64 `yaml:"getLogsMaxAllowedTopics,omitempty" json:"-"`
	// @deprecated: should be removed in a future release
	DeprecatedGetLogsSplitOnError *bool `yaml:"getLogsSplitOnError,omitempty" json:"-"`
	// @deprecated: should be removed in a future release
	DeprecatedGetLogsMaxBlockRange int64 `yaml:"getLogsMaxBlockRange,omitempty" json:"-"`

	QueryShim *EvmQueryShimConfig `yaml:"queryShim,omitempty" json:"queryShim"`
	// Multicall3 packs eth_calls bound for this upstream that share a block into one
	// Multicall3 aggregate3 eth_call, so a vendor billed per request is billed once
	// per pack. Nil (default) sends every eth_call alone.
	Multicall3 *EvmMulticall3Config `yaml:"multicall3,omitempty" json:"multicall3"`
	// CallGasCap is the most gas this upstream lets one eth_call use, in place
	// of the cap eRPC measures. Set it for a node that refuses gas above its
	// cap, which the probe cannot measure, or to correct a measure. 0
	// (default) measures it.
	CallGasCap uint64 `yaml:"callGasCap,omitempty" json:"callGasCap"`
}

// EvmMulticall3Config bounds one pack. A call joins the open pack for its block,
// and the pack is sent MaxWait after its first call or when it holds MaxCalls.
// A call the pack cannot answer exactly (multicall failed, inner call reverted
// or returned nothing) is sent alone, as it would be without packing.
type EvmMulticall3Config struct {
	MaxWait  Duration `yaml:"maxWait,omitempty" json:"maxWait" tstype:"Duration"`
	MaxCalls int      `yaml:"maxCalls,omitempty" json:"maxCalls"`
	// BypassContracts are target addresses whose calls are never packed, for
	// contracts that answer differently when the caller is Multicall3 instead
	// of the zero address (msg.sender or caller-code checks) without reverting.
	// Contracts that revert inside a pack but succeed alone are learned at
	// runtime and need no entry.
	BypassContracts []string `yaml:"bypassContracts,omitempty" json:"bypassContracts"`
}

// EvmQueryShimConfig lets an upstream serve the sub-requests (eth_getBlockByNumber,
// eth_getBlockReceipts, eth_getLogs, debug_traceBlockByNumber) the
// eth_query* executor issues when no native QueryService upstream answers. The
// sub-requests go through the network like any request; the budget bounds the
// work of one MIP-16 page.
type EvmQueryShimConfig struct {
	Enabled        *bool    `yaml:"enabled,omitempty" json:"enabled"`
	AllowedMethods []string `yaml:"allowedMethods,omitempty" json:"allowedMethods"`
	// MaxBlocksPerPage is the budget of blocks one page may scan. A page that
	// reaches it ends at the last scanned block.
	MaxBlocksPerPage int64 `yaml:"maxBlocksPerPage,omitempty" json:"maxBlocksPerPage"`
	// MaxPageDuration is the budget of time one page may scan. A page that
	// reaches it ends at the last complete block, or fails with -32005 when no
	// block completed.
	MaxPageDuration Duration `yaml:"maxPageDuration,omitempty" json:"maxPageDuration" tstype:"Duration"`
}

func (c *EvmQueryShimConfig) Copy() *EvmQueryShimConfig {
	if c == nil {
		return nil
	}
	copied := &EvmQueryShimConfig{
		MaxBlocksPerPage: c.MaxBlocksPerPage,
		MaxPageDuration:  c.MaxPageDuration,
	}
	if c.Enabled != nil {
		v := *c.Enabled
		copied.Enabled = &v
	}
	if c.AllowedMethods != nil {
		copied.AllowedMethods = make([]string, len(c.AllowedMethods))
		copy(copied.AllowedMethods, c.AllowedMethods)
	}
	return copied
}

// AllowsMethod reports whether the shim is enabled for the eth_query* method:
// enabled, and the method matches allowedMethods (empty allows all).
func (c *EvmQueryShimConfig) AllowsMethod(method string) bool {
	if c == nil || c.Enabled == nil || !*c.Enabled {
		return false
	}
	if len(c.AllowedMethods) == 0 {
		return true
	}
	for _, allowed := range c.AllowedMethods {
		if match, err := WildcardMatch(allowed, method); err == nil && match {
			return true
		}
	}
	return false
}

// EvmBlockAvailability defines optional lower/upper block availability expressions for an upstream.
// Presence of lower/upper implies the feature is active. When both are nil, it's effectively off
type EvmBlockAvailabilityConfig struct {
	Lower *EvmAvailabilityBoundConfig `yaml:"lower,omitempty" json:"lower,omitempty"`
	Upper *EvmAvailabilityBoundConfig `yaml:"upper,omitempty" json:"upper,omitempty"`
}

func (c *EvmBlockAvailabilityConfig) Copy() *EvmBlockAvailabilityConfig {
	if c == nil {
		return nil
	}
	out := &EvmBlockAvailabilityConfig{}
	if c.Lower != nil {
		out.Lower = c.Lower.Copy()
	}
	if c.Upper != nil {
		out.Upper = c.Upper.Copy()
	}
	return out
}

// EvmBound represents a single bound definition.
// Exactly one of ExactBlock, LatestMinus, EarliestPlus should be set.
// UpdateRate only applies to earliestBlockPlus bounds: 0 means freeze at first evaluation; >0 means recompute on that cadence.
// For latestBlockMinus, updateRate is ignored: bounds are computed on-demand using the continuously-updated latest block from evmStatePoller.
type EvmAvailabilityProbeType string

const (
	EvmProbeBlockHeader EvmAvailabilityProbeType = "blockHeader"
	EvmProbeEventLogs   EvmAvailabilityProbeType = "eventLogs"
	EvmProbeCallState   EvmAvailabilityProbeType = "callState"
	EvmProbeTraceData   EvmAvailabilityProbeType = "traceData"
)

type EvmAvailabilityBoundConfig struct {
	ExactBlock        *int64                   `yaml:"exactBlock,omitempty" json:"exactBlock,omitempty"`
	LatestBlockMinus  *int64                   `yaml:"latestBlockMinus,omitempty" json:"latestBlockMinus,omitempty"`
	EarliestBlockPlus *int64                   `yaml:"earliestBlockPlus,omitempty" json:"earliestBlockPlus,omitempty"`
	Probe             EvmAvailabilityProbeType `yaml:"probe,omitempty" json:"probe,omitempty"`
	UpdateRate        Duration                 `yaml:"updateRate,omitempty" json:"updateRate,omitempty" tstype:"Duration"`
}

func (c *EvmAvailabilityBoundConfig) Copy() *EvmAvailabilityBoundConfig {
	if c == nil {
		return nil
	}
	out := &EvmAvailabilityBoundConfig{UpdateRate: c.UpdateRate}
	if c.ExactBlock != nil {
		v := *c.ExactBlock
		out.ExactBlock = &v
	}
	if c.LatestBlockMinus != nil {
		v := *c.LatestBlockMinus
		out.LatestBlockMinus = &v
	}
	if c.EarliestBlockPlus != nil {
		v := *c.EarliestBlockPlus
		out.EarliestBlockPlus = &v
	}
	out.Probe = c.Probe
	return out
}

// Moves reports whether this bound follows observed chain state, so a block
// above it now can fall inside it later. exactBlock never moves; an
// earliestBlockPlus with updateRate 0 freezes at its first evaluation.
func (c *EvmAvailabilityBoundConfig) Moves() bool {
	if c == nil {
		return false
	}
	return c.LatestBlockMinus != nil || (c.EarliestBlockPlus != nil && c.UpdateRate > 0)
}

// StatePollerSkipped reports whether skipStatePoller is set: eRPC then sends
// the upstream no request of its own (polls, head asks, probes).
func (c *EvmUpstreamConfig) StatePollerSkipped() bool {
	return c != nil && c.SkipStatePoller != nil && *c.SkipStatePoller
}

// StatePollerIntervalStrict reports whether strictStatePollerInterval is set:
// the block clock then treats statePollerInterval as a hard ceiling.
func (c *EvmUpstreamConfig) StatePollerIntervalStrict() bool {
	return c != nil && c.StrictStatePollerInterval != nil && *c.StrictStatePollerInterval
}

func (c *EvmUpstreamConfig) Copy() *EvmUpstreamConfig {
	if c == nil {
		return nil
	}

	copied := &EvmUpstreamConfig{}
	*copied = *c

	// Deep copy pointer fields to avoid shared state
	if c.StrictStatePollerInterval != nil {
		v := *c.StrictStatePollerInterval
		copied.StrictStatePollerInterval = &v
	}
	if c.BlockAvailability != nil {
		copied.BlockAvailability = c.BlockAvailability.Copy()
	}
	if c.SkipWhenSyncing != nil {
		v := *c.SkipWhenSyncing
		copied.SkipWhenSyncing = &v
	}
	if c.SkipSyncingCheck != nil {
		v := *c.SkipSyncingCheck
		copied.SkipSyncingCheck = &v
	}
	if c.SkipStatePoller != nil {
		v := *c.SkipStatePoller
		copied.SkipStatePoller = &v
	}
	if c.PinLatestTag != nil {
		v := *c.PinLatestTag
		copied.PinLatestTag = &v
	}
	if c.DeprecatedIntegrity != nil {
		copied.DeprecatedIntegrity = c.DeprecatedIntegrity.Copy()
	}
	if c.DeprecatedGetLogsSplitOnError != nil {
		v := *c.DeprecatedGetLogsSplitOnError
		copied.DeprecatedGetLogsSplitOnError = &v
	}
	if c.QueryShim != nil {
		copied.QueryShim = c.QueryShim.Copy()
	}
	if c.Multicall3 != nil {
		v := *c.Multicall3
		v.BypassContracts = slices.Clone(c.Multicall3.BypassContracts)
		copied.Multicall3 = &v
	}

	return copied
}

// SubscriptionSourceMode is when a ws/wss upstream pushes newHeads
// (evm.subscriptionSource).
type SubscriptionSourceMode string

const (
	SubscriptionSourceOff      SubscriptionSourceMode = "off"
	SubscriptionSourceOnDemand SubscriptionSourceMode = "onDemand"
	SubscriptionSourceAlways   SubscriptionSourceMode = "always"
)

// SubscriptionSource is the upstream's evm.subscriptionSource, or, unset,
// onDemand for a ws/wss endpoint and off for any other.
func (u *UpstreamConfig) SubscriptionSource() SubscriptionSourceMode {
	if u.Evm != nil && u.Evm.SubscriptionSource != "" {
		return u.Evm.SubscriptionSource
	}
	if util.IsWsEndpoint(u.Endpoint) {
		return SubscriptionSourceOnDemand
	}
	return SubscriptionSourceOff
}

// IsShadow reports whether the upstream only receives copies of served
// requests (shadow.enabled): it never serves, and never joins the network.
func (u *UpstreamConfig) IsShadow() bool {
	return u != nil && u.Shadow != nil && u.Shadow.Enabled
}

type FailsafeConfig struct {
	MatchMethod   string              `yaml:"matchMethod,omitempty" json:"matchMethod"`
	MatchFinality []DataFinalityState `yaml:"matchFinality,omitempty" json:"matchFinality"`
	// MatchCommitment scopes a network-scope policy by the Solana commitment
	// erpc pins on the wire: the caller's value, else the svm.commitment default
	// that injection writes, else "none". Empty = any. Values are OR-ed and
	// exact (confirmed does not match processed). Non-SVM requests and SVM
	// write methods (sendTransaction, simulateTransaction, requestAirdrop) are "none".
	// Rejected at upstream and connector scopes.
	MatchCommitment []string `yaml:"matchCommitment,omitempty" json:"matchCommitment" tstype:"('none' | 'processed' | 'confirmed' | 'finalized')[]"`
	// MatchRequestKind "user", "*" or "" matches every client request: no
	// eRPC-own request (tracker fetch, head poll, probe) goes through a
	// failsafe policy. "internal" is refused at load.
	MatchRequestKind string                      `yaml:"matchRequestKind,omitempty" json:"matchRequestKind,omitempty" tstype:"'user' | '*'"`
	Retry            *RetryPolicyConfig          `yaml:"retry" json:"retry"`
	CircuitBreaker   *CircuitBreakerPolicyConfig `yaml:"circuitBreaker" json:"circuitBreaker"`
	Timeout          *TimeoutPolicyConfig        `yaml:"timeout" json:"timeout"`
	Hedge            *HedgePolicyConfig          `yaml:"hedge" json:"hedge"`
	Consensus        *ConsensusPolicyConfig      `yaml:"consensus" json:"consensus"`
}

// NetworkFailsafeConfig is the scope-specific alias for network-level
// failsafe policies. By convention, CircuitBreaker is not used at this
// scope (use upstream-scope breakers instead); validation enforces this.
type NetworkFailsafeConfig = FailsafeConfig

// UpstreamFailsafeConfig is the scope-specific alias for per-upstream
// failsafe policies. By convention, Consensus is not used at this
// scope (consensus is a network-scope concern only); validation
// enforces this.
type UpstreamFailsafeConfig = FailsafeConfig

// CacheFailsafeConfig is the scope-specific alias for cache-connector
// failsafe policies. Timeout.Duration and Hedge.Delay support quantile
// (dynamic) mode at this scope, resolved from a per-executor latency
// tracker fed by the connector's own operations (see data/cache_executor.go).
// Consensus is not supported here; validation enforces this.
type CacheFailsafeConfig = FailsafeConfig

func (c *FailsafeConfig) Copy() *FailsafeConfig {
	if c == nil {
		return nil
	}

	copied := &FailsafeConfig{}
	*copied = *c

	// Deep copy the MatchFinality array
	if c.MatchFinality != nil {
		copied.MatchFinality = make([]DataFinalityState, len(c.MatchFinality))
		copy(copied.MatchFinality, c.MatchFinality)
	}

	if c.MatchCommitment != nil {
		copied.MatchCommitment = slices.Clone(c.MatchCommitment)
	}

	if c.Retry != nil {
		copied.Retry = c.Retry.Copy()
	}

	if c.CircuitBreaker != nil {
		copied.CircuitBreaker = c.CircuitBreaker.Copy()
	}

	if c.Timeout != nil {
		copied.Timeout = c.Timeout.Copy()
	}

	if c.Hedge != nil {
		copied.Hedge = c.Hedge.Copy()
	}

	if c.Consensus != nil {
		copied.Consensus = c.Consensus.Copy()
	}

	return copied
}

type RetryPolicyConfig struct {
	MaxAttempts     int      `yaml:"maxAttempts" json:"maxAttempts"`
	Delay           Duration `yaml:"delay,omitempty" json:"delay" tstype:"Duration"`
	BackoffMaxDelay Duration `yaml:"backoffMaxDelay,omitempty" json:"backoffMaxDelay" tstype:"Duration"`
	BackoffFactor   float32  `yaml:"backoffFactor,omitempty" json:"backoffFactor"`
	Jitter          Duration `yaml:"jitter,omitempty" json:"jitter" tstype:"Duration"`
	// EmptyResultAccept lists methods for which an absent (`null`) or unverified
	// empty-set (`[]`) result should be accepted immediately without sweeping or
	// retrying. Valid scalar zeros ("0x0", "0x", 0, false), range-query empty
	// sets ("[]"), and verified empty blocks are already accepted automatically
	// via ResultPresence classification and do not need to be listed here.
	EmptyResultAccept []string `yaml:"emptyResultAccept,omitempty" json:"emptyResultAccept"`
	// Deprecated: use EmptyResultAccept instead. Retained as a yaml-only key for
	// config compatibility; SetDefaults migrates it into EmptyResultAccept.
	EmptyResultIgnore []string `yaml:"emptyResultIgnore,omitempty" json:"-"`
	// EmptyResultMaxAttempts limits total attempts when retries are triggered due to empty responses.
	EmptyResultMaxAttempts int `yaml:"emptyResultMaxAttempts,omitempty" json:"emptyResultMaxAttempts"`
	// EmptyResultDelay is the fixed fallback delay before retrying when the requested
	// data isn't on the upstream yet — an empty/missing-data point-lookup OR an
	// ErrUpstreamBlockUnavailable (same root cause: the block/tx isn't produced or
	// indexed yet). Retries prefer the dynamic block-time delay (EMA block time ×
	// Evm.BlockUnavailableDelayMultiplier); this fixed value is used only before that
	// estimate warms up. (Supersedes the now-deprecated BlockUnavailableDelay.)
	EmptyResultDelay Duration `yaml:"emptyResultDelay,omitempty" json:"emptyResultDelay" tstype:"Duration"`
	// EmptyResultRecheckCache re-reads the cache after a data-not-yet-available
	// retry delay (empty / missing-data / block-unavailable), before the upstream
	// sweep runs again. A block-backed cache connector that ingests the tip within
	// about one block time then serves the retry instead of a remote upstream.
	// Off by default: for a purely remote cache it is a wasted extra read. Not
	// applied inside consensus rounds, where a cache hit would carry no upstream vote.
	EmptyResultRecheckCache *bool `yaml:"emptyResultRecheckCache,omitempty" json:"emptyResultRecheckCache,omitempty"`

	// Deprecated: merged into EmptyResultDelay (same purpose — fixed fallback delay for
	// data-not-available retries). Retained as a yaml-only key so existing configs that
	// still set `blockUnavailableDelay` keep loading; RetryPolicyConfig.SetDefaults
	// migrates the value into EmptyResultDelay and clears this. Not read anywhere at
	// runtime, and hidden from the generated TS types (json:"-") so new configs use
	// emptyResultDelay.
	BlockUnavailableDelay Duration `yaml:"blockUnavailableDelay,omitempty" json:"-"`
}

func (c *RetryPolicyConfig) Copy() *RetryPolicyConfig {
	if c == nil {
		return nil
	}
	copied := &RetryPolicyConfig{}
	*copied = *c
	return copied
}

type CircuitBreakerPolicyConfig struct {
	FailureThresholdCount    uint     `yaml:"failureThresholdCount" json:"failureThresholdCount"`
	FailureThresholdCapacity uint     `yaml:"failureThresholdCapacity" json:"failureThresholdCapacity"`
	HalfOpenAfter            Duration `yaml:"halfOpenAfter,omitempty" json:"halfOpenAfter" tstype:"Duration"`
	SuccessThresholdCount    uint     `yaml:"successThresholdCount" json:"successThresholdCount"`
	SuccessThresholdCapacity uint     `yaml:"successThresholdCapacity" json:"successThresholdCapacity"`
}

func (c *CircuitBreakerPolicyConfig) Copy() *CircuitBreakerPolicyConfig {
	if c == nil {
		return nil
	}
	copied := &CircuitBreakerPolicyConfig{}
	*copied = *c
	return copied
}

// TimeoutPolicyConfig is the timeout policy. Duration is the unified
// AdaptiveDuration — a scalar shorthand ("5s") or an object form
// ({base, quantile, min, max}) for adaptive caps driven by per-method
// latency quantiles.
//
// Wire format also accepts the legacy flat form
// (`duration: 5s, quantile: 0.99, minDuration: 200ms, maxDuration: 10s`)
// — siblings get folded into Duration at YAML/JSON unmarshal time.
type TimeoutPolicyConfig struct {
	Duration *AdaptiveDuration `yaml:"duration,omitempty" json:"duration,omitempty" tstype:"Duration | AdaptiveDuration"`
}

func (c *TimeoutPolicyConfig) Copy() *TimeoutPolicyConfig {
	if c == nil {
		return nil
	}
	return &TimeoutPolicyConfig{Duration: c.Duration.Copy()}
}

// UnmarshalYAML accepts the new unified form (Duration as scalar or
// AdaptiveDuration object) and the legacy flat form with sibling
// quantile/minDuration/maxDuration fields — siblings fold into Duration.
func (c *TimeoutPolicyConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type legacy struct {
		Duration    *AdaptiveDuration `yaml:"duration,omitempty"`
		Quantile    float64           `yaml:"quantile,omitempty"`
		MinDuration Duration          `yaml:"minDuration,omitempty"`
		MaxDuration Duration          `yaml:"maxDuration,omitempty"`
	}
	var raw legacy
	if err := unmarshal(&raw); err != nil {
		return err
	}
	c.Duration = raw.Duration
	c.applyLegacySiblings(raw.Quantile, raw.MinDuration, raw.MaxDuration)
	return nil
}

// UnmarshalJSON mirrors the YAML behaviour for admin/RPC entry points.
func (c *TimeoutPolicyConfig) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	type legacy struct {
		Duration    *AdaptiveDuration `json:"duration,omitempty"`
		Quantile    float64           `json:"quantile,omitempty"`
		MinDuration json.RawMessage   `json:"minDuration,omitempty"`
		MaxDuration json.RawMessage   `json:"maxDuration,omitempty"`
	}
	var raw legacy
	if err := SonicCfg.Unmarshal(data, &raw); err != nil {
		return err
	}
	minD, err := parseJSONDuration(raw.MinDuration)
	if err != nil {
		return fmt.Errorf("timeout.minDuration: %w", err)
	}
	maxD, err := parseJSONDuration(raw.MaxDuration)
	if err != nil {
		return fmt.Errorf("timeout.maxDuration: %w", err)
	}
	c.Duration = raw.Duration
	c.applyLegacySiblings(raw.Quantile, minD, maxD)
	return nil
}

func (c *TimeoutPolicyConfig) applyLegacySiblings(quantile float64, minD, maxD Duration) {
	if quantile == 0 && minD == 0 && maxD == 0 {
		return
	}
	if c.Duration == nil {
		c.Duration = &AdaptiveDuration{}
	}
	// In the legacy flat timeout form (`duration: 30s, quantile: 0.8,
	// minDuration: 3s, maxDuration: 30s`), scalar `duration` was a cold-start
	// fallback rather than an additive base: warm timeouts resolved to
	// clamp(quantile, minDuration, maxDuration). Unmarshaling scalar `duration`
	// populates `Base`, which AdaptiveDuration.Resolve adds to the quantile
	// (`Base + pQ`) and silently pins every legacy quantile timeout at `Max`
	// whenever `duration >= maxDuration`. Clear `Base` when folding a legacy
	// sibling `quantile` onto a scalar-only `Duration`, and keep the scalar as
	// `Max` if `maxDuration` was omitted.
	if quantile > 0 && c.Duration.Base > 0 && c.Duration.Quantile == 0 && c.Duration.Min == 0 && c.Duration.Max == 0 {
		if maxD == 0 {
			maxD = c.Duration.Base
		}
		c.Duration.Base = 0
	}
	if c.Duration.Quantile == 0 {
		c.Duration.Quantile = quantile
	}
	if c.Duration.Min == 0 {
		c.Duration.Min = minD
	}
	if c.Duration.Max == 0 {
		c.Duration.Max = maxD
	}
}

// HedgePolicyConfig is the hedge policy. Delay is the unified
// AdaptiveDuration — scalar shorthand ("100ms") or object form
// ({base, quantile, min, max}) for quantile-driven hedge timing.
//
// Wire format also accepts the legacy flat form
// (`delay: 100ms, quantile: 0.95, minDelay: 50ms, maxDelay: 2s`) —
// siblings get folded into Delay at YAML/JSON unmarshal time.
type HedgePolicyConfig struct {
	Delay    *AdaptiveDuration `yaml:"delay,omitempty" json:"delay,omitempty" tstype:"Duration | AdaptiveDuration"`
	MaxCount int               `yaml:"maxCount" json:"maxCount"`
	// SkipTags excludes upstreams carrying any matching tag (exact or glob, e.g.
	// "tier:expensive") from speculative hedge attempts (idx > 0). Primary and
	// failover attempts are unaffected, so expensive upstreams remain available
	// for genuine failover while speculative latency hedges stay on cheaper tiers.
	SkipTags []string `yaml:"skipTags,omitempty" json:"skipTags,omitempty"`
	// SkipOnRetry, when true, skips hedging on network retry attempts
	// (attempt > 0). Attempt 0 still hedges for tail-latency protection while
	// retries run directly without multiplying load by retries × (1 + maxCount).
	SkipOnRetry    bool `yaml:"skipOnRetry,omitempty" json:"skipOnRetry,omitempty"`
	skipOnRetrySet bool `yaml:"-" json:"-"`
	// StopOnFastFailure, when true, ends the hedge race immediately on a
	// non-consensus sweep when all in-flight attempts finish (pending == 0)
	// before the next hedge timer fires, returning straight to the outer retry
	// policy instead of sleeping for hedgeDelay to run a duplicate full sweep.
	StopOnFastFailure    bool `yaml:"stopOnFastFailure,omitempty" json:"stopOnFastFailure,omitempty"`
	stopOnFastFailureSet bool `yaml:"-" json:"-"`
}

func (c *HedgePolicyConfig) Copy() *HedgePolicyConfig {
	if c == nil {
		return nil
	}
	var skipTags []string
	if c.SkipTags != nil {
		skipTags = make([]string, len(c.SkipTags))
		copy(skipTags, c.SkipTags)
	}
	return &HedgePolicyConfig{
		Delay:                c.Delay.Copy(),
		MaxCount:             c.MaxCount,
		SkipTags:             skipTags,
		SkipOnRetry:          c.SkipOnRetry,
		skipOnRetrySet:       c.skipOnRetrySet,
		StopOnFastFailure:    c.StopOnFastFailure,
		stopOnFastFailureSet: c.stopOnFastFailureSet,
	}
}

// UnmarshalYAML accepts the new unified form (Delay as scalar or
// AdaptiveDuration object) and the legacy flat form with sibling
// quantile/minDelay/maxDelay fields — siblings fold into Delay.
func (c *HedgePolicyConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type legacy struct {
		Delay             *AdaptiveDuration `yaml:"delay,omitempty"`
		MaxCount          int               `yaml:"maxCount,omitempty"`
		SkipTags          []string          `yaml:"skipTags,omitempty"`
		SkipOnRetry       *bool             `yaml:"skipOnRetry,omitempty"`
		StopOnFastFailure *bool             `yaml:"stopOnFastFailure,omitempty"`
		Quantile          float64           `yaml:"quantile,omitempty"`
		MinDelay          Duration          `yaml:"minDelay,omitempty"`
		MaxDelay          Duration          `yaml:"maxDelay,omitempty"`
	}
	var raw legacy
	if err := unmarshal(&raw); err != nil {
		return err
	}
	c.Delay = raw.Delay
	c.MaxCount = raw.MaxCount
	c.SkipTags = raw.SkipTags
	if raw.SkipOnRetry != nil {
		c.SkipOnRetry = *raw.SkipOnRetry
		c.skipOnRetrySet = true
	}
	if raw.StopOnFastFailure != nil {
		c.StopOnFastFailure = *raw.StopOnFastFailure
		c.stopOnFastFailureSet = true
	}
	c.applyLegacySiblings(raw.Quantile, raw.MinDelay, raw.MaxDelay)
	return nil
}

// UnmarshalJSON mirrors the YAML behaviour.
func (c *HedgePolicyConfig) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	type legacy struct {
		Delay             *AdaptiveDuration `json:"delay,omitempty"`
		MaxCount          int               `json:"maxCount,omitempty"`
		SkipTags          []string          `json:"skipTags,omitempty"`
		SkipOnRetry       *bool             `json:"skipOnRetry,omitempty"`
		StopOnFastFailure *bool             `json:"stopOnFastFailure,omitempty"`
		Quantile          float64           `json:"quantile,omitempty"`
		MinDelay          json.RawMessage   `json:"minDelay,omitempty"`
		MaxDelay          json.RawMessage   `json:"maxDelay,omitempty"`
	}
	var raw legacy
	if err := SonicCfg.Unmarshal(data, &raw); err != nil {
		return err
	}
	minD, err := parseJSONDuration(raw.MinDelay)
	if err != nil {
		return fmt.Errorf("hedge.minDelay: %w", err)
	}
	maxD, err := parseJSONDuration(raw.MaxDelay)
	if err != nil {
		return fmt.Errorf("hedge.maxDelay: %w", err)
	}
	c.Delay = raw.Delay
	c.MaxCount = raw.MaxCount
	c.SkipTags = raw.SkipTags
	if raw.SkipOnRetry != nil {
		c.SkipOnRetry = *raw.SkipOnRetry
		c.skipOnRetrySet = true
	}
	if raw.StopOnFastFailure != nil {
		c.StopOnFastFailure = *raw.StopOnFastFailure
		c.stopOnFastFailureSet = true
	}
	c.applyLegacySiblings(raw.Quantile, minD, maxD)
	return nil
}

// hedgePolicyWire is the presence-aware serialization form used by MarshalYAML
// and MarshalJSON so explicit overrides (skipTags: [], skipOnRetry: false,
// stopOnFastFailure: false) survive config dumps and reloads without
// re-inheriting nonzero defaults.
type hedgePolicyWire struct {
	Delay             *AdaptiveDuration `yaml:"delay,omitempty" json:"delay,omitempty"`
	MaxCount          int               `yaml:"maxCount" json:"maxCount"`
	SkipTags          *[]string         `yaml:"skipTags,omitempty" json:"skipTags,omitempty"`
	SkipOnRetry       *bool             `yaml:"skipOnRetry,omitempty" json:"skipOnRetry,omitempty"`
	StopOnFastFailure *bool             `yaml:"stopOnFastFailure,omitempty" json:"stopOnFastFailure,omitempty"`
}

func (c HedgePolicyConfig) toWire() hedgePolicyWire {
	w := hedgePolicyWire{
		Delay:    c.Delay,
		MaxCount: c.MaxCount,
	}
	if c.SkipTags != nil {
		cp := make([]string, len(c.SkipTags))
		copy(cp, c.SkipTags)
		w.SkipTags = &cp
	}
	if c.SkipOnRetry || c.skipOnRetrySet {
		v := c.SkipOnRetry
		w.SkipOnRetry = &v
	}
	if c.StopOnFastFailure || c.stopOnFastFailureSet {
		v := c.StopOnFastFailure
		w.StopOnFastFailure = &v
	}
	return w
}

func (c HedgePolicyConfig) MarshalYAML() (interface{}, error) {
	return c.toWire(), nil
}

func (c HedgePolicyConfig) MarshalJSON() ([]byte, error) {
	return SonicCfg.Marshal(c.toWire())
}

func (c *HedgePolicyConfig) applyLegacySiblings(quantile float64, minD, maxD Duration) {
	if quantile == 0 && minD == 0 && maxD == 0 {
		return
	}
	if c.Delay == nil {
		c.Delay = &AdaptiveDuration{}
	}
	if c.Delay.Quantile == 0 {
		c.Delay.Quantile = quantile
	}
	if c.Delay.Min == 0 {
		c.Delay.Min = minD
	}
	if c.Delay.Max == 0 {
		c.Delay.Max = maxD
	}
}

type ConsensusLowParticipantsBehavior string

const (
	ConsensusLowParticipantsBehaviorReturnError                 ConsensusLowParticipantsBehavior = "returnError"
	ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult ConsensusLowParticipantsBehavior = "acceptMostCommonValidResult"
	ConsensusLowParticipantsBehaviorPreferBlockHeadLeader       ConsensusLowParticipantsBehavior = "preferBlockHeadLeader"
	ConsensusLowParticipantsBehaviorOnlyBlockHeadLeader         ConsensusLowParticipantsBehavior = "onlyBlockHeadLeader"
)

type ConsensusDisputeBehavior string

const (
	ConsensusDisputeBehaviorReturnError                 ConsensusDisputeBehavior = "returnError"
	ConsensusDisputeBehaviorAcceptMostCommonValidResult ConsensusDisputeBehavior = "acceptMostCommonValidResult"
	ConsensusDisputeBehaviorPreferBlockHeadLeader       ConsensusDisputeBehavior = "preferBlockHeadLeader"
	ConsensusDisputeBehaviorOnlyBlockHeadLeader         ConsensusDisputeBehavior = "onlyBlockHeadLeader"
)

type ConsensusPolicyConfig struct {
	MaxParticipants         int                              `yaml:"maxParticipants" json:"maxParticipants"`
	AgreementThreshold      int                              `yaml:"agreementThreshold,omitempty" json:"agreementThreshold"`
	DisputeBehavior         ConsensusDisputeBehavior         `yaml:"disputeBehavior,omitempty" json:"disputeBehavior"`
	LowParticipantsBehavior ConsensusLowParticipantsBehavior `yaml:"lowParticipantsBehavior,omitempty" json:"lowParticipantsBehavior"`
	PunishMisbehavior       *PunishMisbehaviorConfig         `yaml:"punishMisbehavior,omitempty" json:"punishMisbehavior"`
	DisputeLogLevel         string                           `yaml:"disputeLogLevel,omitempty" json:"disputeLogLevel"` // "trace", "debug", "info", "warn", "error"
	IgnoreFields            map[string][]string              `yaml:"ignoreFields,omitempty" json:"ignoreFields"`
	PreferNonEmpty          *bool                            `yaml:"preferNonEmpty,omitempty" json:"preferNonEmpty"`
	PreferLargerResponses   *bool                            `yaml:"preferLargerResponses,omitempty" json:"preferLargerResponses"`
	MisbehaviorsDestination *MisbehaviorsDestinationConfig   `yaml:"misbehaviorsDestination,omitempty" json:"misbehaviorsDestination"`
	// PreferHighestValueFor specifies methods that should use highest-value comparison
	// instead of hash-based consensus. Map key is method name, value is array of field paths.
	// Field paths: "result" for direct result value (e.g., eth_getTransactionCount returns hex),
	// or field name for nested result objects (e.g., "nonce" for result.nonce).
	// When multiple fields are specified, they act as tie-breakers in order.
	PreferHighestValueFor map[string][]string `yaml:"preferHighestValueFor,omitempty" json:"preferHighestValueFor"`
	// BlockEvidenceFields is an opt-in that weakens the empty-outside-retention
	// waiver. It names, per method, the response field paths that carry the
	// winning answer's own block number ("result", a flat field such as
	// "blockNumber", or "*.field" for array results). When neither the request
	// nor a non-winner gives the waiver a block, it trusts this one. The
	// agreeing upstreams then vouch for their own claim: two that collude can
	// get a fabricated hash lookup served. A non-winner that contradicts the
	// block still fails the waiver closed.
	BlockEvidenceFields map[string][]string `yaml:"blockEvidenceFields,omitempty" json:"blockEvidenceFields,omitempty"`
	// FireAndForget when true, allows consensus to return a response to the client immediately
	// upon short-circuit, but does NOT cancel in-flight requests to other upstreams.
	// This is useful for write operations like eth_sendRawTransaction where you want to
	// broadcast the transaction to as many nodes as possible while still returning quickly.
	// Default is false (normal behavior - cancel remaining requests on short-circuit).
	// An explicit false overlays a true base under extends; an omitted field does not.
	FireAndForget bool `yaml:"fireAndForget,omitempty" json:"fireAndForget"`
	// fireAndForgetSet is true when YAML or JSON contained the key, including
	// an explicit false. A Go composite literal does not set it.
	fireAndForgetSet bool `yaml:"-" json:"-"`

	// LazyParticipants, when true on a K-of-N policy (maxParticipants > agreementThreshold),
	// launches only the minimum initial wave required for a strictly unassailable quorum
	// (max(agreementThreshold, floor(maxParticipants/2) + 1, promotedRequiredParticipants))
	// and holds remaining tiebreaker slots in reserve. Reserve slots are launched
	// immediately when the initial wave cannot short-circuit (upstream failure,
	// empty response, disagreement, composition dispute) or when TiebreakerDelay
	// (or half of an armed wait cap) elapses while waiting on a slow participant.
	// Automatically falls back to eager dispatch when fireAndForget,
	// preferLargerResponses, preferHighestValueFor, tx broadcast, or
	// requiredParticipants with minAgreement > 0 applies.
	// Default is false (eager dispatch of all maxParticipants).
	LazyParticipants    bool `yaml:"lazyParticipants,omitempty" json:"lazyParticipants,omitempty"`
	lazyParticipantsSet bool `yaml:"-" json:"-"`

	// TiebreakerDelay caps how long a lazyParticipants round waits before launching
	// a reserve tiebreaker slot when the initial wave has not yet short-circuited
	// (protecting tail latency against a stalled initial-wave upstream). Accepts a
	// duration scalar ("50ms") or an AdaptiveDuration object ({base, quantile, min, max}).
	// Ignored when LazyParticipants is false.
	TiebreakerDelay *AdaptiveDuration `yaml:"tiebreakerDelay,omitempty" json:"tiebreakerDelay,omitempty" tstype:"Duration | AdaptiveDuration"`

	// MaxWaitOnResult caps how long consensus waits for additional participants
	// AFTER at least one non-empty response has arrived. Use this to bound
	// p99 latency when most upstreams are fast but one is a slow straggler:
	// once a real answer is in hand, give the rest at most this long to
	// confirm or dispute, then resolve with what we have.
	//
	// Accepts a duration scalar ("200ms") or an AdaptiveDuration object
	// ({base, quantile, min, max}) for adaptive caps driven by per-method
	// latency quantiles. Defaults are applied when consensus is configured
	// but this field is omitted — see common/defaults.go.
	MaxWaitOnResult *AdaptiveDuration `yaml:"maxWaitOnResult,omitempty" json:"maxWaitOnResult,omitempty" tstype:"Duration | AdaptiveDuration"`

	// MaxWaitOnEmpty caps how long consensus waits for additional participants
	// AFTER the first response (of any kind — empty, error, or non-empty)
	// has arrived. Typically set larger than MaxWaitOnResult because an
	// operator is more patient when no useful data is in hand yet.
	//
	// Same shape as MaxWaitOnResult; defaults applied when consensus is set.
	MaxWaitOnEmpty *AdaptiveDuration `yaml:"maxWaitOnEmpty,omitempty" json:"maxWaitOnEmpty,omitempty" tstype:"Duration | AdaptiveDuration"`

	// RequiredParticipants enforces a minimum number of consensus
	// participants carrying a given tag. Each entry says "at least
	// `minParticipants` of the upstreams that participate must match
	// `tag`". The engine front-loads enough tag-matching upstreams into
	// the participant set so the first `maxParticipants` drawn satisfy
	// every entry — without changing `maxParticipants` itself.
	//
	// Best-effort and governed by the EXISTING consensus behaviors: if a
	// required group has fewer healthy upstreams than requested (or the
	// quotas can't all fit within `maxParticipants`), consensus simply
	// runs with what it can promote and the resulting participation is
	// handled by `lowParticipantsBehavior` / `agreementThreshold` exactly
	// like any other low-participation tick. Empty (default) = disabled.
	RequiredParticipants []*ConsensusRequiredParticipant `yaml:"requiredParticipants,omitempty" json:"requiredParticipants,omitempty"`

	// Extends names a one-level base for this named policy: another entry in
	// `policies`, or "default" for the inline consensus block. Resolved at
	// load (SetDefaults): the base is copied, this policy's set fields overlay
	// it (explicit requiredParticipants: [] clears quotas), then defaults run
	// on the result. Without Extends a named policy starts from stock defaults,
	// not the inline block — operators who want the shared hygiene say
	// extends: default explicitly (feature §2). Only meaningful on named
	// policies; ignored on the inline block.
	Extends string `yaml:"extends,omitempty" json:"extends,omitempty"`

	// CustomPolicy, when set, enables the pre-round consensus-policy selector.
	// Its EvalFunction is freeform operator JS `(ctx) => string | null` run once
	// per request before fan-out; the returned name selects one of the named
	// `Policies` to govern the round. An empty/null result, an unknown name, or
	// any eval failure falls closed to THIS (the enclosing/inline) config, which
	// is therefore the strictest default. Nil (default) = selector disabled and
	// the inline config governs every round.
	CustomPolicy *ConsensusCustomPolicyConfig `yaml:"customPolicy,omitempty" json:"customPolicy,omitempty"`

	// Policies is the set of named policies the selector can choose from. Each
	// value is a full ConsensusPolicyConfig; the selector's returned name keys
	// into this map. Names not present here resolve to the inline default
	// (fail-closed). Nested CustomPolicy/Policies on a named policy are ignored —
	// selection happens once, at the top level. Empty (default) = no named
	// policies (only the inline default exists).
	Policies map[string]*ConsensusPolicyConfig `yaml:"policies,omitempty" json:"policies,omitempty"`

	// CacheableResponses marks whether responses produced under this policy may
	// be persisted by the cache. Consensus.Run stamps the winning response with
	// this value; Cache.Set combines it with cachingStrategy (feature
	// cacheable-responses). Omit defaults: inline / fail-closed "default" →
	// true; named policies.* → false (stamped before extends so extends:default
	// does not inherit the inline true).
	CacheableResponses *bool `yaml:"cacheableResponses,omitempty" json:"cacheableResponses,omitempty"`
}

// ConsensusDefaultPolicyName is the reserved label reported (metric +
// X-ERPC-Consensus-Policy header) whenever a round runs under the inline
// default policy — either because the eval returned null or because it fell
// closed. It cannot be used as a key in consensus.policies, so the label
// stays unambiguous between "selector chose the policy named default" and
// "selector fell closed to the inline default".
const ConsensusDefaultPolicyName = "default"

// ConsensusCustomPolicyConfig configures the pre-round consensus-policy
// selector. EvalFunction is the operator-supplied JS expression evaluating to
// `(ctx) => string | null`; EvalTimeout caps its wall-clock per request (an
// overrun fails closed to the default policy). See common/defaults.go for the
// EvalTimeout default.
type ConsensusCustomPolicyConfig struct {
	EvalFunction string   `yaml:"evalFunction" json:"evalFunction"`
	EvalTimeout  Duration `yaml:"evalTimeout,omitempty" json:"evalTimeout,omitempty" tstype:"Duration"`
}

func (c *ConsensusCustomPolicyConfig) Copy() *ConsensusCustomPolicyConfig {
	if c == nil {
		return nil
	}
	copied := *c
	return &copied
}

// ConsensusRequiredParticipant is one tag-quota entry for
// `consensus.requiredParticipants`. `Tag` is a glob pattern (`*`, `?`)
// matched against each upstream's `tags`; `MinParticipants` is the minimum
// number of matching upstreams that must be in the consensus participant
// set (pool quota, best-effort). `MinAgreement` is the minimum number of
// matching upstreams that must be part of the WINNING response group
// (winner-composition quota, hard-enforced: a winner that does not satisfy
// it becomes a composition dispute regardless of disputeBehavior). A single
// upstream can satisfy multiple entries it matches.
type ConsensusRequiredParticipant struct {
	Tag             string `yaml:"tag" json:"tag"`
	MinParticipants int    `yaml:"minParticipants" json:"minParticipants"`
	MinAgreement    int    `yaml:"minAgreement,omitempty" json:"minAgreement,omitempty"`
	// WaiveAgreementOnMissingData, when true, waives this entry's MinAgreement
	// winner-composition quota for a round in which at least MinAgreement
	// distinct tag-matching participants returned ErrEndpointMissingData and
	// no matching participant returned data. Sibling errors do not block the
	// count; a matching successful result holds the quota so disagreement
	// cannot be waived away. When no non-empty group meets threshold, releasing
	// the quota also lets a lone at-threshold permanent MissingData group (e.g.
	// archive skip -32009) win over waived transient abstainers (e.g. pruned
	// internals -32001) without weakening the permanence split for unwaived
	// peers. Default false = the quota is never waived (strict).
	WaiveAgreementOnMissingData bool `yaml:"waiveAgreementOnMissingData,omitempty" json:"waiveAgreementOnMissingData,omitempty"`
	// WaiveAgreementOnEmptyOutsideRetention, when true, waives this entry's
	// MinAgreement quota for a round in which at least MinAgreement distinct
	// tag-matching participants returned an EMPTY result, no matching
	// participant returned a non-empty result, AND the block is older than
	// RetentionBlocks behind the observed chain head. It lets an abstainer that
	// legitimately pruned old history (e.g. post-EIP-4444) fall out of the
	// quota without weakening the quota for recent data — a null on a recent
	// block still holds the quota and disputes. The block is the one the
	// client's request names. A hash lookup names none, so its answer's block
	// counts only once an upstream outside the agreeing set confirms it;
	// agreeing upstreams cannot fabricate the proof unless the policy opts
	// into BlockEvidenceFields. Tag requests never waive.
	// A matching sibling that returned data also holds the quota (that is a
	// real vote, not a prune). Sibling errors do not block the empty count.
	// Requires RetentionBlocks > 0.
	// Default false = the quota is never waived on empty (strict).
	WaiveAgreementOnEmptyOutsideRetention bool `yaml:"waiveAgreementOnEmptyOutsideRetention,omitempty" json:"waiveAgreementOnEmptyOutsideRetention,omitempty"`
	// RetentionBlocks is the depth, in blocks behind the observed chain head,
	// that this participant is expected to retain. It defines the boundary for
	// WaiveAgreementOnEmptyOutsideRetention: a requested block is "outside
	// retention" when head - requestedBlock > RetentionBlocks. Only meaningful
	// when WaiveAgreementOnEmptyOutsideRetention is set. Default 0 = no
	// retention boundary (the empty-waiver never fires).
	RetentionBlocks int64 `yaml:"retentionBlocks,omitempty" json:"retentionBlocks,omitempty"`
}

// UnmarshalYAML records whether fireAndForget was present, including an
// explicit false. A bool field cannot tell omit from false; extends overlay
// needs that distinction and the public field stays a bool.
func (c *ConsensusPolicyConfig) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || value.Tag == "!!null" {
		return nil
	}
	type plain ConsensusPolicyConfig
	// Decode directly from the node graph instead of marshal→decode, so YAML
	// anchors/aliases defined OUTSIDE this subtree resolve correctly (Copilot
	// finding: re-encoding the subtree dropped anchor definitions and broke a
	// child policy referencing a parent anchor with "unknown anchor").
	var raw plain
	if err := value.Decode(&raw); err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), "common.plain", "common.ConsensusPolicyConfig"))
	}
	// Strict unknown-field validation over the node's keys (KnownFields is
	// not available on node.Decode), preserving the startup-error contract.
	if err := consensusPolicyRejectUnknownFields(value); err != nil {
		return err
	}
	*c = ConsensusPolicyConfig(raw)
	c.fireAndForgetSet = yamlMapHasKey(value, "fireAndForget")
	c.lazyParticipantsSet = yamlMapHasKey(value, "lazyParticipants")
	return nil
}

// consensusPolicyRejectUnknownFields fails startup on any key in the
// consensus mapping that is not a known ConsensusPolicyConfig field, matching
// the strictness yaml KnownFields gave before node-based decode.
func consensusPolicyRejectUnknownFields(value *yaml.Node) error {
	if value == nil || value.Kind != yaml.MappingNode {
		return nil
	}
	known := map[string]bool{
		"maxParticipants": true, "agreementThreshold": true, "disputeBehavior": true,
		"lowParticipantsBehavior": true, "preferNonEmpty": true, "preferLargerResponses": true,
		"preferHighestValueFor": true, "ignoreFields": true, "punishMisbehavior": true,
		"misbehaviorsDestination": true, "requiredParticipants": true, "blockEvidenceFields": true,
		"fireAndForget": true, "lazyParticipants": true, "tiebreakerDelay": true,
		"maxWaitOnResult": true, "maxWaitOnEmpty": true,
		"disputeLogLevel": true, "customPolicy": true, "policies": true, "extends": true,
		"cacheableResponses": true,
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		if !known[key] {
			return fmt.Errorf("consensus: unknown field %q", key)
		}
	}
	return nil
}

func yamlMapHasKey(value *yaml.Node, key string) bool {
	if value == nil || value.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		if value.Content[i].Value == key {
			return true
		}
	}
	return false
}

// UnmarshalJSON matches UnmarshalYAML so a JSON config (admin or TS stringify
// that bypasses the YAML decoder) still overlays an explicit false.
func (c *ConsensusPolicyConfig) UnmarshalJSON(data []byte) error {
	type plain ConsensusPolicyConfig
	var raw plain
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*c = ConsensusPolicyConfig(raw)
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	_, c.fireAndForgetSet = keys["fireAndForget"]
	_, c.lazyParticipantsSet = keys["lazyParticipants"]
	return nil
}

func (c *ConsensusPolicyConfig) Copy() *ConsensusPolicyConfig {
	if c == nil {
		return nil
	}
	copied := &ConsensusPolicyConfig{}
	*copied = *c

	if c.PunishMisbehavior != nil {
		copied.PunishMisbehavior = c.PunishMisbehavior.Copy()
	}

	if c.MisbehaviorsDestination != nil {
		copied.MisbehaviorsDestination = c.MisbehaviorsDestination.Copy()
	}

	if c.IgnoreFields != nil {
		copied.IgnoreFields = make(map[string][]string, len(c.IgnoreFields))
		for method, fields := range c.IgnoreFields {
			copied.IgnoreFields[method] = make([]string, len(fields))
			copy(copied.IgnoreFields[method], fields)
		}
	}

	if c.PreferHighestValueFor != nil {
		copied.PreferHighestValueFor = make(map[string][]string, len(c.PreferHighestValueFor))
		for method, fields := range c.PreferHighestValueFor {
			copied.PreferHighestValueFor[method] = make([]string, len(fields))
			copy(copied.PreferHighestValueFor[method], fields)
		}
	}

	if c.BlockEvidenceFields != nil {
		copied.BlockEvidenceFields = make(map[string][]string, len(c.BlockEvidenceFields))
		for method, fields := range c.BlockEvidenceFields {
			copied.BlockEvidenceFields[method] = make([]string, len(fields))
			copy(copied.BlockEvidenceFields[method], fields)
		}
	}

	copied.MaxWaitOnResult = c.MaxWaitOnResult.Copy()
	copied.MaxWaitOnEmpty = c.MaxWaitOnEmpty.Copy()
	copied.TiebreakerDelay = c.TiebreakerDelay.Copy()

	if c.PreferNonEmpty != nil {
		v := *c.PreferNonEmpty
		copied.PreferNonEmpty = &v
	}
	if c.PreferLargerResponses != nil {
		v := *c.PreferLargerResponses
		copied.PreferLargerResponses = &v
	}
	if c.CacheableResponses != nil {
		v := *c.CacheableResponses
		copied.CacheableResponses = &v
	}

	if c.RequiredParticipants != nil {
		copied.RequiredParticipants = make([]*ConsensusRequiredParticipant, len(c.RequiredParticipants))
		for i, rp := range c.RequiredParticipants {
			if rp == nil {
				continue
			}
			rpCopy := *rp
			copied.RequiredParticipants[i] = &rpCopy
		}
	}

	copied.CustomPolicy = c.CustomPolicy.Copy()

	if c.Policies != nil {
		copied.Policies = make(map[string]*ConsensusPolicyConfig, len(c.Policies))
		for name, p := range c.Policies {
			copied.Policies[name] = p.Copy()
		}
	}

	return copied
}

type MisbehaviorsDestinationType string

const (
	MisbehaviorsDestinationTypeFile MisbehaviorsDestinationType = "file"
	MisbehaviorsDestinationTypeS3   MisbehaviorsDestinationType = "s3"
)

type MisbehaviorsDestinationConfig struct {
	// Type of destination: "file" or "s3"
	Type MisbehaviorsDestinationType `yaml:"type" json:"type" tstype:"'file' | 's3'"`

	// Path for file destination, or S3 URI (s3://bucket/prefix/) for S3 destination
	Path string `yaml:"path" json:"path"`

	// Pattern for generating file names. Supports placeholders:
	// {dateByHour} - formatted as 2006-01-02-15
	// {dateByDay} - formatted as 2006-01-02
	// {method} - the RPC method name
	// {networkId} - the network ID with : replaced by _
	// {instanceId} - unique instance identifier
	FilePattern string `yaml:"filePattern,omitempty" json:"filePattern"`

	// S3-specific settings for bulk flushing
	S3 *S3FlushConfig `yaml:"s3,omitempty" json:"s3,omitempty"`
}

type S3FlushConfig struct {
	// Maximum number of records to buffer before flushing (default: 100)
	MaxRecords int `yaml:"maxRecords,omitempty" json:"maxRecords"`

	// Maximum size in bytes to buffer before flushing (default: 1MB)
	MaxSize int64 `yaml:"maxSize,omitempty" json:"maxSize"`

	// Maximum time to wait before flushing buffered records (default: 60s)
	FlushInterval Duration `yaml:"flushInterval,omitempty" json:"flushInterval" tstype:"Duration"`

	// AWS region for S3 bucket (defaults to AWS_REGION env var)
	Region string `yaml:"region,omitempty" json:"region"`

	// Custom S3 endpoint URL for S3-compatible providers (Tigris, MinIO, R2, …).
	// Empty = real AWS S3. When set, path-style addressing is used.
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint"`

	// AWS credentials config (optional). If not specified, uses standard AWS credential chain:
	// 1. Environment variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY)
	// 2. IAM role (for EC2/ECS/EKS)
	// 3. Shared credentials file (~/.aws/credentials)
	// Supported modes: "env", "file", "secret"
	Credentials *AwsAuthConfig `yaml:"credentials,omitempty" json:"credentials,omitempty"`

	// Content type for uploaded files (default: "application/jsonl")
	ContentType string `yaml:"contentType,omitempty" json:"contentType"`
}

func (c *MisbehaviorsDestinationConfig) Copy() *MisbehaviorsDestinationConfig {
	if c == nil {
		return nil
	}
	copied := &MisbehaviorsDestinationConfig{
		Type:        c.Type,
		Path:        c.Path,
		FilePattern: c.FilePattern,
	}
	if c.S3 != nil {
		copied.S3 = &S3FlushConfig{
			MaxRecords:    c.S3.MaxRecords,
			MaxSize:       c.S3.MaxSize,
			FlushInterval: c.S3.FlushInterval,
			Region:        c.S3.Region,
			Endpoint:      c.S3.Endpoint,
			ContentType:   c.S3.ContentType,
		}
		if c.S3.Credentials != nil {
			// AwsAuthConfig already exists in the codebase
			creds := *c.S3.Credentials
			copied.S3.Credentials = &creds
		}
	}
	return copied
}

type PunishMisbehaviorConfig struct {
	DisputeThreshold uint     `yaml:"disputeThreshold" json:"disputeThreshold"`
	DisputeWindow    Duration `yaml:"disputeWindow,omitempty" json:"disputeWindow" tstype:"Duration"`
	SitOutPenalty    Duration `yaml:"sitOutPenalty,omitempty" json:"sitOutPenalty" tstype:"Duration"`
}

func (c *PunishMisbehaviorConfig) Copy() *PunishMisbehaviorConfig {
	if c == nil {
		return nil
	}
	copied := &PunishMisbehaviorConfig{}
	*copied = *c
	return copied
}

type RateLimiterConfig struct {
	Store   *RateLimitStoreConfig    `yaml:"store,omitempty" json:"store"`
	Budgets []*RateLimitBudgetConfig `yaml:"budgets" json:"budgets" tstype:"RateLimitBudgetConfig[]"`
}

type RateLimitBudgetConfig struct {
	Id    string                 `yaml:"id" json:"id"`
	Rules []*RateLimitRuleConfig `yaml:"rules,omitempty" json:"rules,omitempty" tstype:"RateLimitRuleConfig[]"`
	// CreditUnits prices methods for this budget's countMode: credit rules. "*"
	// is the fallback, an unpriced method costs 1, and a method priced 0 is
	// exempt. An upstream on rateLimitCountMode: credit prices from its vendor
	// instead and may not combine the two.
	CreditUnits map[string]int64 `yaml:"creditUnits,omitempty" json:"creditUnits,omitempty"`
	// GetLogsMaxAllowedRange, when > 0, overrides evm.getLogsMaxAllowedRange for
	// requests whose user is assigned to this budget across all EVM networks
	// unless a more specific entry in GetLogsMaxAllowedRangeByNetwork matches.
	GetLogsMaxAllowedRange int64 `yaml:"getLogsMaxAllowedRange,omitempty" json:"getLogsMaxAllowedRange,omitempty"`
	// GetLogsMaxAllowedRangeByNetwork overrides evm.getLogsMaxAllowedRange for
	// specific EVM networks (keyed by network ID, network alias, or wildcard
	// pattern such as "evm:1" or "evm:*") for requests whose user is assigned to
	// this budget. Exact network ID matches win over exact alias matches, which
	// win over wildcard patterns; among multiple matching wildcards the smallest
	// positive limit wins.
	GetLogsMaxAllowedRangeByNetwork map[string]int64 `yaml:"getLogsMaxAllowedRangeByNetwork,omitempty" json:"getLogsMaxAllowedRangeByNetwork,omitempty"`
}

// ResolveGetLogsMaxAllowedRange returns the effective eth_getLogs block-range
// limit configured on this budget for the given network (by canonical ID and
// optional alias/label), or 0 when the budget defines no override for it.
func (b *RateLimitBudgetConfig) ResolveGetLogsMaxAllowedRange(networkId, networkLabel string) int64 {
	if b == nil {
		return 0
	}
	if len(b.GetLogsMaxAllowedRangeByNetwork) > 0 {
		if networkId != "" {
			if v, ok := b.GetLogsMaxAllowedRangeByNetwork[networkId]; ok && v > 0 {
				return v
			}
		}
		if networkLabel != "" && networkLabel != networkId {
			if v, ok := b.GetLogsMaxAllowedRangeByNetwork[networkLabel]; ok && v > 0 {
				return v
			}
		}
		var wildcardLimit int64
		for pattern, v := range b.GetLogsMaxAllowedRangeByNetwork {
			if v <= 0 || !strings.Contains(pattern, "*") {
				continue
			}
			matched := false
			if networkId != "" {
				if m, err := WildcardMatch(pattern, networkId); err == nil && m {
					matched = true
				}
			}
			if !matched && networkLabel != "" && networkLabel != networkId {
				if m, err := WildcardMatch(pattern, networkLabel); err == nil && m {
					matched = true
				}
			}
			if matched && (wildcardLimit == 0 || v < wildcardLimit) {
				wildcardLimit = v
			}
		}
		if wildcardLimit > 0 {
			return wildcardLimit
		}
	}
	if b.GetLogsMaxAllowedRange > 0 {
		return b.GetLogsMaxAllowedRange
	}
	return 0
}

type RateLimitRuleConfig struct {
	Method   string `yaml:"method" json:"method"`
	MaxCount uint32 `yaml:"maxCount" json:"maxCount"`
	// Period is the canonical period selector. Supported: second, minute, hour, day, week, month, year
	Period     RateLimitPeriod `yaml:"period" json:"period" tstype:"RateLimitPeriod"`
	WaitTime   Duration        `yaml:"waitTime,omitempty" json:"waitTime,omitempty" tstype:"Duration"`
	PerIP      bool            `yaml:"perIP,omitempty" json:"perIP,omitempty"`
	PerUser    bool            `yaml:"perUser,omitempty" json:"perUser,omitempty"`
	PerNetwork bool            `yaml:"perNetwork,omitempty" json:"perNetwork,omitempty"`
	// CountMode selects what this rule counts. "request" charges 1 per call and
	// counts per method. "credit" charges the method's cost from the budget's
	// creditUnits and pools all methods into one counter, making maxCount a
	// wallet. Empty inherits the caller's mode.
	CountMode RateLimitCountMode `yaml:"countMode,omitempty" json:"countMode,omitempty"`
}

// ScopeString returns a comma-separated list of enabled scopes in deterministic order.
// Possible values: "user", "network", "ip". Empty string if no scope-specific flags are enabled.
func (c *RateLimitRuleConfig) ScopeString() string {
	scopes := make([]string, 0, 3)
	if c.PerUser {
		scopes = append(scopes, "user")
	}
	if c.PerNetwork {
		scopes = append(scopes, "network")
	}
	if c.PerIP {
		scopes = append(scopes, "ip")
	}
	return strings.Join(scopes, ",")
}

// CountModeString returns the count mode with the empty default resolved.
func (c *RateLimitRuleConfig) CountModeString() string {
	if c.CountMode == "" {
		return string(RateLimitCountModeRequest)
	}
	return string(c.CountMode)
}

// RateLimitPeriod enumerates supported periods for rate limiting.
// It is an int enum to enable strong typing in TypeScript generation, while
// marshaling to JSON/YAML as human-readable strings like "second", "minute", etc.
type RateLimitPeriod int

const (
	RateLimitPeriodSecond RateLimitPeriod = iota
	RateLimitPeriodMinute
	RateLimitPeriodHour
	RateLimitPeriodDay
	RateLimitPeriodWeek
	RateLimitPeriodMonth
	RateLimitPeriodYear
)

func (p RateLimitPeriod) String() string {
	switch p {
	case RateLimitPeriodSecond:
		return "second"
	case RateLimitPeriodMinute:
		return "minute"
	case RateLimitPeriodHour:
		return "hour"
	case RateLimitPeriodDay:
		return "day"
	case RateLimitPeriodWeek:
		return "week"
	case RateLimitPeriodMonth:
		return "month"
	case RateLimitPeriodYear:
		return "year"
	default:
		return "unknown"
	}
}

func (p RateLimitPeriod) MarshalYAML() (interface{}, error) {
	return p.String(), nil
}

func (p RateLimitPeriod) MarshalJSON() ([]byte, error) {
	return SonicCfg.Marshal(p.String())
}

// Backward-compat: accept Go duration strings (e.g., 1s, 1m, 1h, 24h, 7d, 30d, 365d) and map to enum.
func (p *RateLimitPeriod) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Try as integer enum first (YAML integer values like period: 1)
	var i int
	if err := unmarshal(&i); err == nil {
		switch RateLimitPeriod(i) {
		case RateLimitPeriodSecond, RateLimitPeriodMinute, RateLimitPeriodHour, RateLimitPeriodDay,
			RateLimitPeriodWeek, RateLimitPeriodMonth, RateLimitPeriodYear:
			*p = RateLimitPeriod(i)
			return nil
		default:
			return fmt.Errorf("rate limiter period must be one of: second, minute, hour, day, week, month, year (got %d)", i)
		}
	}

	// Try as string (enum name or duration expression)
	var s string
	if err := unmarshal(&s); err == nil {
		ls := strings.ToLower(strings.TrimSpace(s))
		switch ls {
		case "second", "1s":
			*p = RateLimitPeriodSecond
			return nil
		case "minute", "1m", "60s":
			*p = RateLimitPeriodMinute
			return nil
		case "hour", "1h", "3600s":
			*p = RateLimitPeriodHour
			return nil
		case "day", "24h", "1d", "86400s":
			*p = RateLimitPeriodDay
			return nil
		case "week", "7d", "168h", "604800s":
			*p = RateLimitPeriodWeek
			return nil
		case "month", "30d", "720h", "2592000s":
			*p = RateLimitPeriodMonth
			return nil
		case "year", "365d", "8760h", "31536000s":
			*p = RateLimitPeriodYear
			return nil
		default:
			// Try as duration expression (e.g., 1s)
			if d, err := time.ParseDuration(s); err == nil {
				switch d {
				case time.Second:
					*p = RateLimitPeriodSecond
				case time.Minute:
					*p = RateLimitPeriodMinute
				case time.Hour:
					*p = RateLimitPeriodHour
				case 24 * time.Hour:
					*p = RateLimitPeriodDay
				case 7 * 24 * time.Hour:
					*p = RateLimitPeriodWeek
				case 30 * 24 * time.Hour:
					*p = RateLimitPeriodMonth
				case 365 * 24 * time.Hour:
					*p = RateLimitPeriodYear
				default:
					return fmt.Errorf("rate limiter period must be one of: second, minute, hour, day, week, month, year (got %s)", s)
				}
				return nil
			}
			return fmt.Errorf("rate limiter period must be one of: second, minute, hour, day, week, month, year (got %s)", s)
		}
	}
	// Neither integer nor string matched
	return fmt.Errorf("invalid period type; expected string enum, integer enum, or duration like '1s'")
}

func (p RateLimitPeriod) Unit() pb.RateLimitResponse_RateLimit_Unit {
	switch p {
	case RateLimitPeriodSecond:
		return pb.RateLimitResponse_RateLimit_SECOND
	case RateLimitPeriodMinute:
		return pb.RateLimitResponse_RateLimit_MINUTE
	case RateLimitPeriodHour:
		return pb.RateLimitResponse_RateLimit_HOUR
	case RateLimitPeriodDay:
		return pb.RateLimitResponse_RateLimit_DAY
	case RateLimitPeriodWeek:
		return pb.RateLimitResponse_RateLimit_WEEK
	case RateLimitPeriodMonth:
		return pb.RateLimitResponse_RateLimit_MONTH
	case RateLimitPeriodYear:
		return pb.RateLimitResponse_RateLimit_YEAR
	default:
		return pb.RateLimitResponse_RateLimit_UNKNOWN
	}
}

func (c *Config) HasRateLimiterBudget(id string) bool {
	return c.RateLimiterBudget(id) != nil
}

// RateLimiterBudget returns the budget with the given id, or nil.
func (c *Config) RateLimiterBudget(id string) *RateLimitBudgetConfig {
	if c.RateLimiters == nil {
		return nil
	}
	for _, budget := range c.RateLimiters.Budgets {
		if budget != nil && budget.Id == id {
			return budget
		}
	}
	return nil
}

type ProxyPoolConfig struct {
	ID   string   `yaml:"id" json:"id"`
	Urls []string `yaml:"urls" json:"urls"`
}

type MethodsConfig struct {
	PreserveDefaultMethods bool                          `yaml:"preserveDefaultMethods,omitempty" json:"preserveDefaultMethods"`
	Definitions            map[string]*CacheMethodConfig `yaml:"definitions,omitempty" json:"definitions"`

	// lowerIndex is a lowercase-keyed snapshot of Definitions built by
	// SetDefaults so FindMethodConfig resolves a non-canonical casing with one
	// map lookup instead of scanning every entry per request.
	lowerIndex map[string]*CacheMethodConfig
}

type NetworkConfig struct {
	Architecture      NetworkArchitecture      `yaml:"architecture" json:"architecture" tstype:"TsNetworkArchitecture"`
	RateLimitBudget   string                   `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget"`
	Failsafe          []*FailsafeConfig        `yaml:"failsafe,omitempty" json:"failsafe"`
	Evm               *EvmNetworkConfig        `yaml:"evm,omitempty" json:"evm"`
	Svm               *SvmNetworkConfig        `yaml:"svm,omitempty" json:"svm"`
	SelectionPolicy   *SelectionPolicyConfig   `yaml:"selectionPolicy,omitempty" json:"selectionPolicy"`
	DirectiveDefaults *DirectiveDefaultsConfig `yaml:"directiveDefaults,omitempty" json:"directiveDefaults"`
	Alias             string                   `yaml:"alias,omitempty" json:"alias"`
	Methods           *MethodsConfig           `yaml:"methods,omitempty" json:"methods"`
	Multiplexing      *bool                    `yaml:"multiplexing,omitempty" json:"multiplexing"`
	StaticResponses   []*StaticResponseConfig  `yaml:"staticResponses,omitempty" json:"staticResponses,omitempty"`
	Failover          *FailoverConfig          `yaml:"failover,omitempty" json:"failover"`
	// Integrity overrides the project-wide data-integrity configuration for this
	// network. Merges over the project block (network wins).
	Integrity *IntegrityConfig `yaml:"integrity,omitempty" json:"integrity,omitempty"`
	// CacheKeySuffix, when set, is inserted into the JSON-RPC cache partition
	// key as {networkId}:{suffix}:{blockRef} so two networks that share a
	// chainId (and a Redis) do not collide. Empty keeps {networkId}:{blockRef}.
	// When {networkId}:{suffix} is itself a valid network id, colons in the
	// network id are escaped; see CachePartitionKey.
	CacheKeySuffix string `yaml:"cacheKeySuffix,omitempty" json:"cacheKeySuffix"`
	// MaxClientBatchSize caps how many requests one client JSON-RPC batch may
	// address to this network. Unset inherits networkDefaults; unset there or
	// 0 means no limit. An over-limit batch runs none of its requests.
	// Distinct from upstream jsonRpc.batchMaxSize, which shapes the batches
	// eRPC itself sends to an upstream.
	MaxClientBatchSize *int `yaml:"maxClientBatchSize,omitempty" json:"maxClientBatchSize"`
	// MaxResponseBytes caps one upstream JSON-RPC response body in bytes,
	// counted after gzip decompression. Unset inherits networkDefaults; unset
	// there or 0 means no limit. Reading stops as soon as the limit is crossed
	// so oversized responses cannot exhaust proxy memory.
	MaxResponseBytes *int64 `yaml:"maxResponseBytes,omitempty" json:"maxResponseBytes"`
	// PollDemandCooldown is how long the network's upstreams keep their state
	// polls after its last client request on this instance (spec §6.8 poll
	// demand).
	PollDemandCooldown Duration `yaml:"pollDemandCooldown,omitempty" json:"pollDemandCooldown" tstype:"Duration"`
}

// StaticResponseConfig declares a canned JSON-RPC response for a specific
// (method, params) pair on a network. When an inbound request matches, the
// configured response is returned immediately and no upstream is contacted.
// Useful for chains that deviate from client assumptions (for example, chains
// whose genesis block is not 0) where probing upstreams would yield errors
// or inconsistent data.
type StaticResponseConfig struct {
	Method   string                    `yaml:"method" json:"method"`
	Params   []interface{}             `yaml:"params,omitempty" json:"params,omitempty"`
	Response *StaticResponseBodyConfig `yaml:"response" json:"response"`
}

// StaticResponseBodyConfig holds the JSON-RPC payload to serve. Exactly one
// of Result or Error must be set.
type StaticResponseBodyConfig struct {
	Result interface{}                `yaml:"result,omitempty" json:"result"`
	Error  *StaticResponseErrorConfig `yaml:"error,omitempty" json:"error"`
}

// StaticResponseErrorConfig mirrors a JSON-RPC error object.
type StaticResponseErrorConfig struct {
	Code    int         `yaml:"code" json:"code"`
	Message string      `yaml:"message" json:"message"`
	Data    interface{} `yaml:"data,omitempty" json:"data"`
}

func (n *NetworkConfig) MultiplexingEnabled() bool {
	if n == nil || n.Multiplexing == nil {
		return true
	}
	return *n.Multiplexing
}

// MaxResponseBytesLimit returns the configured per-response byte cap, or 0
// when unlimited.
func (n *NetworkConfig) MaxResponseBytesLimit() int64 {
	if n == nil || n.MaxResponseBytes == nil || *n.MaxResponseBytes <= 0 {
		return 0
	}
	return *n.MaxResponseBytes
}

// UnmarshalYAML provides backward compatibility for old single failsafe object format
func (n *NetworkConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Define a type alias to avoid recursion
	type rawNetworkConfig NetworkConfig
	raw := (*rawNetworkConfig)(n)

	// Try unmarshaling normally first
	err := unmarshal(raw)
	if err == nil {
		return nil
	}

	// Save the original error - it might be more informative
	originalErr := err

	// Check if the error is about unknown fields - if so, return it as is
	// This preserves errors like "field maxCount not found in type"
	errStr := err.Error()
	if strings.Contains(errStr, "not found in type") ||
		strings.Contains(errStr, "unknown field") {
		return originalErr
	}

	// If that fails, try the old format with single failsafe object
	type oldNetworkConfig struct {
		Architecture       NetworkArchitecture      `yaml:"architecture"`
		RateLimitBudget    string                   `yaml:"rateLimitBudget,omitempty"`
		Failsafe           *FailsafeConfig          `yaml:"failsafe,omitempty"`
		Evm                *EvmNetworkConfig        `yaml:"evm,omitempty"`
		Svm                *SvmNetworkConfig        `yaml:"svm,omitempty"`
		SelectionPolicy    *SelectionPolicyConfig   `yaml:"selectionPolicy,omitempty"`
		DirectiveDefaults  *DirectiveDefaultsConfig `yaml:"directiveDefaults,omitempty"`
		Alias              string                   `yaml:"alias,omitempty"`
		Methods            *MethodsConfig           `yaml:"methods,omitempty"`
		StaticResponses    []*StaticResponseConfig  `yaml:"staticResponses,omitempty"`
		CacheKeySuffix     string                   `yaml:"cacheKeySuffix,omitempty"`
		Failover           *FailoverConfig          `yaml:"failover,omitempty"`
		MaxClientBatchSize *int                     `yaml:"maxClientBatchSize,omitempty"`
		MaxResponseBytes   *int64                   `yaml:"maxResponseBytes,omitempty"`
	}

	var old oldNetworkConfig
	if err := unmarshal(&old); err != nil {
		// If both formats fail, return the original error as it's likely more informative
		// about the actual problem (like invalid field names)
		return originalErr
	}

	// Convert old format to new format
	n.Architecture = old.Architecture
	n.RateLimitBudget = old.RateLimitBudget
	n.Evm = old.Evm
	n.Svm = old.Svm
	n.SelectionPolicy = old.SelectionPolicy
	n.DirectiveDefaults = old.DirectiveDefaults
	n.Alias = old.Alias
	n.Methods = old.Methods
	n.StaticResponses = old.StaticResponses
	n.CacheKeySuffix = old.CacheKeySuffix
	n.Failover = old.Failover
	n.MaxClientBatchSize = old.MaxClientBatchSize
	n.MaxResponseBytes = old.MaxResponseBytes

	if old.Failsafe != nil {
		// Ensure MatchMethod has a default value for backward compatibility
		if old.Failsafe.MatchMethod == "" {
			old.Failsafe.MatchMethod = "*"
		}
		n.Failsafe = []*FailsafeConfig{old.Failsafe}
	}

	return nil
}

type DirectiveDefaultsConfig struct {
	RetryEmpty        *bool       `yaml:"retryEmpty,omitempty" json:"retryEmpty"`
	RetryPending      *bool       `yaml:"retryPending,omitempty" json:"retryPending"`
	SkipCacheRead     interface{} `yaml:"skipCacheRead,omitempty" json:"skipCacheRead"`
	UseUpstream       *string     `yaml:"useUpstream,omitempty" json:"useUpstream"`
	SkipInterpolation *bool       `yaml:"skipInterpolation,omitempty" json:"skipInterpolation"`
	SkipConsensus     *bool       `yaml:"skipConsensus,omitempty" json:"skipConsensus"`

	// Validation: Block Integrity
	EnforceHighestBlock        *bool `yaml:"enforceHighestBlock,omitempty" json:"enforceHighestBlock"`
	EnforceGetLogsBlockRange   *bool `yaml:"enforceGetLogsBlockRange,omitempty" json:"enforceGetLogsBlockRange"`
	EnforceNonNullTaggedBlocks *bool `yaml:"enforceNonNullTaggedBlocks,omitempty" json:"enforceNonNullTaggedBlocks"`

	// --- Deprecated data-integrity validation flags ---
	//
	// Deprecated: data integrity is now configured via the `integrity` block
	// (projects[].integrity / networks[].integrity). These per-check flags are
	// retained only so existing YAML still parses. At startup the flags that map
	// to a current check are translated into `integrity.checks` by
	// migrateLegacyIntegrityChecks (an explicit `integrity` block wins per check);
	// they are NOT read at runtime, except validateTransactionsRoot: false,
	// which also says the network's roots are not Ethereum's trie, so the
	// chain tracker takes gasUsed 0 as an empty block. The receipt-count /
	// expected-block / receipt-to-transaction flags have no equivalent in
	// the new model and are accepted but ignored. See
	// docs/pages/config/failsafe/integrity.mdx.
	DeprecatedValidateTransactionsRoot        *bool   `yaml:"validateTransactionsRoot,omitempty" json:"validateTransactionsRoot"`
	DeprecatedValidateHeaderFieldLengths      *bool   `yaml:"validateHeaderFieldLengths,omitempty" json:"validateHeaderFieldLengths"`
	DeprecatedValidateTransactionFields       *bool   `yaml:"validateTransactionFields,omitempty" json:"validateTransactionFields"`
	DeprecatedValidateTransactionBlockInfo    *bool   `yaml:"validateTransactionBlockInfo,omitempty" json:"validateTransactionBlockInfo"`
	DeprecatedEnforceLogIndexStrictIncrements *bool   `yaml:"enforceLogIndexStrictIncrements,omitempty" json:"enforceLogIndexStrictIncrements"`
	DeprecatedValidateTxHashUniqueness        *bool   `yaml:"validateTxHashUniqueness,omitempty" json:"validateTxHashUniqueness"`
	DeprecatedValidateTransactionIndex        *bool   `yaml:"validateTransactionIndex,omitempty" json:"validateTransactionIndex"`
	DeprecatedValidateLogFields               *bool   `yaml:"validateLogFields,omitempty" json:"validateLogFields"`
	DeprecatedValidateLogsBloomEmptiness      *bool   `yaml:"validateLogsBloomEmptiness,omitempty" json:"validateLogsBloomEmptiness"`
	DeprecatedValidateLogsBloomMatch          *bool   `yaml:"validateLogsBloomMatch,omitempty" json:"validateLogsBloomMatch"`
	DeprecatedValidateReceiptTransactionMatch *bool   `yaml:"validateReceiptTransactionMatch,omitempty" json:"validateReceiptTransactionMatch"`
	DeprecatedValidateContractCreation        *bool   `yaml:"validateContractCreation,omitempty" json:"validateContractCreation"`
	DeprecatedReceiptsCountExact              *int64  `yaml:"receiptsCountExact,omitempty" json:"receiptsCountExact"`
	DeprecatedReceiptsCountAtLeast            *int64  `yaml:"receiptsCountAtLeast,omitempty" json:"receiptsCountAtLeast"`
	DeprecatedValidationExpectedBlockHash     *string `yaml:"validationExpectedBlockHash,omitempty" json:"validationExpectedBlockHash"`
	DeprecatedValidationExpectedBlockNumber   *int64  `yaml:"validationExpectedBlockNumber,omitempty" json:"validationExpectedBlockNumber"`
}

func (d *DirectiveDefaultsConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type raw DirectiveDefaultsConfig
	if err := unmarshal((*raw)(d)); err != nil {
		return err
	}
	// Normalize SkipCacheRead: accept both bool and string from YAML, store as string.
	if d.SkipCacheRead != nil {
		d.SkipCacheRead = fmt.Sprintf("%v", d.SkipCacheRead)
	}
	return nil
}

func (d *DirectiveDefaultsConfig) UnmarshalJSON(data []byte) error {
	type raw DirectiveDefaultsConfig
	if err := SonicCfg.Unmarshal(data, (*raw)(d)); err != nil {
		return err
	}
	if d.SkipCacheRead != nil {
		d.SkipCacheRead = fmt.Sprintf("%v", d.SkipCacheRead)
	}
	return nil
}

// SvmNetworkConfig mirrors EvmNetworkConfig for SVM networks.
// Most fields are Solana-specific and do not have EVM equivalents.
type SvmNetworkConfig struct {
	// Chain identifies which SVM chain this network runs on. Defaults to "solana"
	// when empty for backward compatibility. Set explicitly for forks/variants
	// such as "fogo" or "eclipse" so eRPC can host multiple SVM chains side by
	// side without network-ID or cache-key collisions.
	//
	// When Chain is empty or "solana", the derived NetworkId is "svm:<cluster>"
	// — identical to the pre-multi-chain format. For any other Chain value the
	// NetworkId is "svm:<chain>:<cluster>".
	Chain string `yaml:"chain,omitempty" json:"chain"`

	// Cluster the upstreams of this network serve (e.g. "mainnet-beta", "devnet").
	// The NetworkId is derived from this value together with Chain — see the
	// Chain field above for the exact format.
	Cluster string `yaml:"cluster,omitempty" json:"cluster"`

	// Commitment is the default commitment level injected into requests whose params
	// omit one. One of "finalized", "confirmed", "processed". No default: when unset,
	// no commitment is injected and each upstream's own server-side default governs
	// (Solana's is "finalized"). Set this to pin one commitment across all upstreams
	// so the cache and consensus key on identical data regardless of vendor defaults;
	// note that doing so makes finality classification track the configured level.
	Commitment string `yaml:"commitment,omitempty" json:"commitment"`

	// StatePollerDebounce sets the minimum interval between polls of an upstream's
	// slot/health view. Default: 400ms (one slot).
	StatePollerDebounce Duration `yaml:"statePollerDebounce,omitempty" json:"statePollerDebounce" tstype:"Duration"`

	// SkipProcessedSlotProbe skips the state poller's getSlot(processed)
	// probe and lets the finalized probe feed LatestSlot. Default false
	// (probe runs) — correct for any finality gap. Set true only on chains
	// finalizing within ~1 slot of the processed tip (Alpenglow); on
	// ~32-slot-gap chains (TowerBFT) it shifts the shred-lag cordon and
	// availability windows by that gap. Plain bool: unset and false are the
	// same (poll), matching the opt-in skip framing.
	SkipProcessedSlotProbe bool `yaml:"skipProcessedSlotProbe,omitempty" json:"skipProcessedSlotProbe,omitempty"`

	// IdempotentTransactionBroadcast enables idempotency handling for SVM
	// sendTransaction / sendRawTransaction. When enabled (default), preflight
	// AlreadyProcessed rejections are converted into synthetic success responses
	// carrying the signed transaction's first base58 signature so broadcast
	// fan-out and client retries remain idempotent.
	// Set to false to disable this behavior and return raw upstream errors.
	IdempotentTransactionBroadcast *bool `yaml:"idempotentTransactionBroadcast,omitempty" json:"idempotentTransactionBroadcast,omitempty"`

	// MaxFinalizedSlotLag bounds how many slots an upstream's FinalizedSlot may
	// trail the pool's highest FinalizedSlot before it is excluded from
	// consensus voting on finalized data. Only applied when a consensus policy
	// is active AND the request's resolved finality is Finalized.
	//
	// Pointer so an explicit 0 is distinguishable from "unset": nil takes the
	// 100-slot default (filled by SetDefaults, the only place that materializes
	// it), an explicit 0 disables the filter entirely. A plain int64 collapses
	// those two cases and makes the documented disable switch unreachable.
	// Readers downstream of SetDefaults just check `lag != nil && *lag > 0`.
	MaxFinalizedSlotLag *int64 `yaml:"maxFinalizedSlotLag,omitempty" json:"maxFinalizedSlotLag,omitempty"`

	// EnforceBlockAvailability controls whether the networkPreForward_getBlock
	// guard is active. When enabled (default), getBlock/getConfirmedBlock
	// requests for slots above the highest indexed slot known to any upstream
	// are short-circuited with ErrEndpointMissingData before hitting providers
	// — saving quota and triggering the 500ms indexing-lag retry immediately.
	// Set to false to disable the guard when ShredInsertSlot tracking is
	// unavailable or unreliable on a given deployment.
	EnforceBlockAvailability *bool `yaml:"enforceBlockAvailability,omitempty" json:"enforceBlockAvailability,omitempty"`

	// ServedTip configures how the network derives the latest/finalized slot
	// it advertises (getSlot) from its upstreams, and the finalized slot up
	// to which a slot counts as rooted for retries (IsSlotProvenRooted). The
	// maxFinalizedSlotLag filter does not use it. See SvmServedTipConfig.
	ServedTip *SvmServedTipConfig `yaml:"servedTip,omitempty" json:"servedTip,omitempty"`
}

// SvmServedTipConfig controls the served-tip ballot over the SVM state
// pollers' latest and finalized slots.
type SvmServedTipConfig struct {
	// Quorum is how many upstreams must already report a slot before it is
	// advertised: an integer >= 1, or "majority" (floor(N/2)+1 of N). Unset
	// keeps the SVM default, "majority" (unlike evm.servedTip.quorum, whose
	// default is 2). 1 advertises the highest slot any upstream reports, so
	// one fresh upstream is not held back by slower ones. Below "majority",
	// one upstream's finalized report can mark near-tip slots as rooted,
	// which ends retries for a missing or empty finalized answer early, and
	// consensus no longer treats the latest slot as a corroborated head.
	Quorum ServedTipQuorum `yaml:"quorum,omitempty" json:"quorum,omitempty" tstype:"number | 'majority'"`
}

// ServedTipQuorum is the SVM network's served-tip quorum; unset is
// ServedTipQuorumMajority. Nil-receiver safe.
func (s *SvmNetworkConfig) ServedTipQuorum() ServedTipQuorum {
	if s == nil || s.ServedTip == nil || s.ServedTip.Quorum == 0 {
		return ServedTipQuorumMajority
	}
	return s.ServedTip.Quorum
}

// SvmUpstreamConfig carries per-upstream SVM settings.
type SvmUpstreamConfig struct {
	// Chain identifies which SVM chain this upstream serves. Must match the
	// network-level Chain. Empty defaults to "solana" for backward compat.
	Chain string `yaml:"chain,omitempty" json:"chain"`

	// Cluster this upstream serves. Must match the network-level cluster for the
	// upstream to be eligible.
	Cluster string `yaml:"cluster,omitempty" json:"cluster"`

	// CheckGenesisHash opts unknown clusters in to runtime validation via getGenesisHash
	// at bootstrap. Known clusters (mainnet-beta, devnet, testnet) are always validated
	// regardless of this flag: a single getGenesisHash RPC runs at bootstrap and is
	// compared against the hardcoded genesis-hash table — a mismatch OR a fetch failure
	// fails the upstream, catching nodes mis-pointed at the wrong cluster (and refusing
	// to register one we could not verify). For unknown clusters the same check (with
	// no table comparison) runs only when this flag is set; otherwise it is skipped so
	// private/local clusters with no published genesis hash still work.
	CheckGenesisHash bool `yaml:"checkGenesisHash,omitempty" json:"checkGenesisHash"`

	// StatePollerDebounce is a hard per-upstream override for the poll fan-out
	// gate. When non-zero it short-circuits networks[*].svm.statePollerDebounce
	// for this upstream only (same precedence shape as upstreams[*].evm.statePollerDebounce).
	// Zero / omit inherits the network debounce after defaults. Does not disable
	// the poller — 0 means inherit, never "off".
	StatePollerDebounce Duration `yaml:"statePollerDebounce,omitempty" json:"statePollerDebounce" tstype:"Duration"`

	// BlockAvailability is an operator restriction on the slot window this
	// upstream may serve. Only what the operator declares is enforced; the
	// upstream's oldest stored block (getBlocksWithLimit(0, 1)) is probed for
	// every upstream and anchors a firstAvailableSlotPlus bound, mirroring EVM's
	// earliestBlockPlus. Unknown floor = unbounded.
	BlockAvailability *SvmBlockAvailabilityConfig `yaml:"blockAvailability,omitempty" json:"blockAvailability"`
	// SkipStatePoller turns off background polling (getSlot, getHealth,
	// getMaxShredInsertSlot, the first-available-slot probe) for this
	// upstream, e.g. a fallback that bills every request. The upstream then
	// has no known slot, which the slot filters treat as unknown, so it stays
	// selectable. Genesis-hash validation (checkGenesisHash) still runs.
	SkipStatePoller *bool `yaml:"skipStatePoller,omitempty" json:"skipStatePoller"`
}

// SvmBlockAvailabilityConfig is the per-upstream declared slot window.
// Presence of lower/upper implies the restriction is active. When both are
// nil, it is effectively off.
type SvmBlockAvailabilityConfig struct {
	Lower *SvmAvailabilityBoundConfig `yaml:"lower,omitempty" json:"lower,omitempty"`
	Upper *SvmAvailabilityBoundConfig `yaml:"upper,omitempty" json:"upper,omitempty"`
}

func (c *SvmBlockAvailabilityConfig) Copy() *SvmBlockAvailabilityConfig {
	if c == nil {
		return nil
	}
	out := &SvmBlockAvailabilityConfig{}
	if c.Lower != nil {
		out.Lower = c.Lower.Copy()
	}
	if c.Upper != nil {
		out.Upper = c.Upper.Copy()
	}
	return out
}

// SvmAvailabilityBoundConfig is a single declared slot bound.
// Exactly one of ExactSlot, LatestSlotMinus, FirstAvailableSlotPlus must be set.
// UpdateRate applies only to firstAvailableSlotPlus: how often the floor it
// anchors on is re-probed. 0 freezes it after the first observation, as EVM.
type SvmAvailabilityBoundConfig struct {
	ExactSlot              *int64   `yaml:"exactSlot,omitempty" json:"exactSlot,omitempty"`
	LatestSlotMinus        *int64   `yaml:"latestSlotMinus,omitempty" json:"latestSlotMinus,omitempty"`
	FirstAvailableSlotPlus *int64   `yaml:"firstAvailableSlotPlus,omitempty" json:"firstAvailableSlotPlus,omitempty"`
	UpdateRate             Duration `yaml:"updateRate,omitempty" json:"updateRate,omitempty" tstype:"Duration"`
}

func (c *SvmAvailabilityBoundConfig) Copy() *SvmAvailabilityBoundConfig {
	if c == nil {
		return nil
	}
	out := &SvmAvailabilityBoundConfig{UpdateRate: c.UpdateRate}
	if c.ExactSlot != nil {
		v := *c.ExactSlot
		out.ExactSlot = &v
	}
	if c.LatestSlotMinus != nil {
		v := *c.LatestSlotMinus
		out.LatestSlotMinus = &v
	}
	if c.FirstAvailableSlotPlus != nil {
		v := *c.FirstAvailableSlotPlus
		out.FirstAvailableSlotPlus = &v
	}
	return out
}

// Moves reports whether this bound follows observed chain state, so a slot
// above it now can fall inside it later. exactSlot never moves.
func (c *SvmAvailabilityBoundConfig) Moves() bool {
	if c == nil {
		return false
	}
	return c.LatestSlotMinus != nil || c.FirstAvailableSlotPlus != nil
}

// UpperBoundSkipRetryable decides whether a skip above an upstream's declared
// upper bound is worth another round once every upstream has declined. Waiting
// helps only when the bound moves, the target stays put, and the gap is within
// horizon. A target derived from the tip advances with a tip-derived bound, so
// the gap never closes.
func UpperBoundSkipRetryable(target, bound, horizon int64, boundMoves, targetFromTip bool) bool {
	return boundMoves && !targetFromTip && target-bound <= horizon
}

func (s *SvmUpstreamConfig) Copy() *SvmUpstreamConfig {
	if s == nil {
		return nil
	}
	out := *s
	if s.BlockAvailability != nil {
		out.BlockAvailability = s.BlockAvailability.Copy()
	}
	if s.SkipStatePoller != nil {
		v := *s.SkipStatePoller
		out.SkipStatePoller = &v
	}
	return &out
}

type EvmNetworkConfig struct {
	ChainId                     int64    `yaml:"chainId" json:"chainId"`
	FallbackFinalityDepth       int64    `yaml:"fallbackFinalityDepth,omitempty" json:"fallbackFinalityDepth"`
	FallbackStatePollerDebounce Duration `yaml:"fallbackStatePollerDebounce,omitempty" json:"fallbackStatePollerDebounce" tstype:"Duration"`
	// HeadClockMinInterval sets a minimum spacing (floor) between block clock
	// head fetches on this network. When > 0, the block clock paces fetches to
	// at most once per HeadClockMinInterval instead of every block time, and
	// passes that pace to Head Mesh freshness/lease checks. 0 (default) keeps
	// existing per-block pacing.
	HeadClockMinInterval Duration            `yaml:"headClockMinInterval,omitempty" json:"headClockMinInterval,omitempty" tstype:"Duration"`
	Integrity            *EvmIntegrityConfig `yaml:"integrity,omitempty" json:"integrity"`

	// ServedTip configures how the network derives the "latest"/"finalized"
	// block it advertises to clients (and enforces via block-availability).
	// Nil uses the defaults: quorum 2, regression guard on, no guarantees. See
	// EvmServedTipConfig.
	ServedTip *EvmServedTipConfig `yaml:"servedTip,omitempty" json:"servedTip,omitempty"`
	// ChainTracker configures the network's chain trackers: how far back they
	// hold the chain and follow reorgs.
	ChainTracker *EvmChainTrackerConfig `yaml:"chainTracker,omitempty" json:"chainTracker,omitempty"`
	// VirtualFilters configures eRPC-managed stateful EVM filters
	// (eth_newFilter, eth_newBlockFilter, eth_getFilterChanges,
	// eth_getFilterLogs, eth_uninstallFilter) backed by shared state, cache,
	// and stateless upstream reads.
	VirtualFilters             *EvmVirtualFiltersConfig `yaml:"virtualFilters,omitempty" json:"virtualFilters,omitempty"`
	GetLogsMaxAllowedRange     int64                    `yaml:"getLogsMaxAllowedRange,omitempty" json:"getLogsMaxAllowedRange"`
	GetLogsMaxAllowedAddresses int64                    `yaml:"getLogsMaxAllowedAddresses,omitempty" json:"getLogsMaxAllowedAddresses"`
	GetLogsMaxAllowedTopics    int64                    `yaml:"getLogsMaxAllowedTopics,omitempty" json:"getLogsMaxAllowedTopics"`
	GetLogsSplitOnError        *bool                    `yaml:"getLogsSplitOnError,omitempty" json:"getLogsSplitOnError"`
	GetLogsSplitConcurrency    int                      `yaml:"getLogsSplitConcurrency,omitempty" json:"getLogsSplitConcurrency"`
	// GetLogsSplitNetworkConcurrency caps the eth_getLogs split sub-requests in
	// flight across all requests on this network on one eRPC instance. Waiting
	// sub-requests take free slots in turns: user by user, then client batch by
	// client batch, so one caller's backlog cannot starve another caller.
	// Zero uses twice GetLogsSplitConcurrency.
	GetLogsSplitNetworkConcurrency int `yaml:"getLogsSplitNetworkConcurrency,omitempty" json:"getLogsSplitNetworkConcurrency"`
	// GetLogsMaxAllowedBatchRange caps the blocks that the eth_getLogs requests
	// of one client JSON-RPC batch may span together on this network. A request
	// that would take its batch past the cap fails with
	// ErrGetLogsExceededMaxAllowedBatchRange (HTTP 413) before the cache read;
	// the batch's other requests still run. Zero (the default) sets no cap.
	GetLogsMaxAllowedBatchRange int64 `yaml:"getLogsMaxAllowedBatchRange,omitempty" json:"getLogsMaxAllowedBatchRange"`
	// GetLogsMaxResponseBytes caps the total size of a MERGED eth_getLogs response —
	// the sum of every sub-response a split assembles, not the size of any one piece.
	// Splitting exists to get past an upstream's per-request limits, so once a request
	// is split there is no remaining bound on what the client can make the proxy hold
	// in memory: a range the upstream refuses is halved, fetched concurrently, and
	// merged whole. This is the only bound on that total.
	//
	// Sub-requests are cancelled as soon as the running total crosses the cap, so the
	// in-flight ones do not materialise either, and the client gets
	// ErrGetLogsExceededMaxAllowedResponseSize (HTTP 413) — a distinct code from
	// ErrEndpointRequestTooLarge precisely so it does NOT feed the splitting path that
	// produced the response.
	//
	// Zero (the default) disables the cap and preserves the historical behaviour.
	GetLogsMaxResponseBytes int64 `yaml:"getLogsMaxResponseBytes,omitempty" json:"getLogsMaxResponseBytes"`
	// TraceFilterSplitOnError controls reactive splitting for trace_filter and
	// arbtrace_filter requests when the upstream returns a range-too-large error.
	// Nil disables the feature.
	TraceFilterSplitOnError *bool `yaml:"traceFilterSplitOnError,omitempty" json:"traceFilterSplitOnError"`
	// TraceFilterSplitConcurrency caps in-flight sub-requests when a trace_filter
	// or arbtrace_filter request is split. Zero falls back to 10.
	TraceFilterSplitConcurrency int `yaml:"traceFilterSplitConcurrency,omitempty" json:"traceFilterSplitConcurrency"`
	// CallGasCap is the most gas one eth_call may use on this network: eRPC
	// lowers a larger gas to it, as a node lowers it to its own cap. 0
	// (default) takes the highest cap that CallGasCapQuorum of the network's
	// upstreams give (upstreams[].evm.callGasCap, else measured); routing
	// sends a call to those first. A value above it is a promise fewer
	// upstreams keep, so it fails sooner when they are down.
	CallGasCap uint64 `yaml:"callGasCap,omitempty" json:"callGasCap"`
	// CallGasCapQuorum is how many upstreams must give the default CallGasCap:
	// an integer >= 1, or "majority" (floor(N/2)+1 of N). Unset uses
	// DefaultServedTipQuorum (2), so one node's large cap is never promised
	// alone. With fewer upstreams than the quorum, the cap is the one all of
	// them give.
	CallGasCapQuorum ServedTipQuorum `yaml:"callGasCapQuorum,omitempty" json:"callGasCapQuorum,omitempty" tstype:"number | 'majority'"`
	// EnforceBlockAvailability controls whether the network should enforce per-upstream
	// block availability bounds (upper/lower) for methods by default. Method-level config may override.
	// When nil or true, enforcement is enabled.
	EnforceBlockAvailability *bool `yaml:"enforceBlockAvailability,omitempty" json:"enforceBlockAvailability,omitempty"`

	// MaxRetryableBlockDistance controls the maximum block distance for which an upstream
	// block unavailability error is considered retryable. If the requested block is within
	// this distance from the upstream's latest block, the error is retryable (upstream may catch up).
	// If the distance is larger, the error is not retryable (upstream is too far behind).
	// Default: 128 blocks.
	MaxRetryableBlockDistance *int64 `yaml:"maxRetryableBlockDistance,omitempty" json:"maxRetryableBlockDistance,omitempty"`

	// Deprecated: replaced by ResultPresence classification. Retained as a yaml-only
	// key so existing configs keep loading; SetDefaults warns and ignores it.
	MarkEmptyAsErrorMethods []string `yaml:"markEmptyAsErrorMethods,omitempty" json:"-"`

	// LocalAnswers turns off eRPC's own answer for a method on this network:
	// `{net_peerCount: false}` routes net_peerCount to the upstreams. Every
	// method in LocalAnswerMethods is answered by eRPC unless set false here.
	LocalAnswers map[string]bool `yaml:"localAnswers,omitempty" json:"localAnswers,omitempty"`

	// DynamicBlockTimeDebounceMultiplier scales the EMA-estimated block time to derive
	// the debounce interval for block polling. A value of 0.7 means debounce = 70% of
	// the estimated block time, preferring fresher data at the cost of slightly more
	// polling. Lower values reduce staleness risk; higher values reduce RPC calls.
	// Default: 0.7 (30% under the estimated block time).
	DynamicBlockTimeDebounceMultiplier *float64 `yaml:"dynamicBlockTimeDebounceMultiplier,omitempty" json:"dynamicBlockTimeDebounceMultiplier,omitempty"`

	// FinalizedDebounceDepthMultiplier sets how stale an upstream's finalized block may
	// get before the state poller fetches it again, as a fraction of the chain's
	// finality depth in time: (latest - finalized) x EMA block time x multiplier. The
	// result applies only when it is longer than the regular debounce. Finalized
	// advances once per finality window, so polling it at the latest-block cadence
	// mostly returns the same number. 0 disables it (finalized uses the regular debounce).
	// Default: 0.05 (refresh about 20 times per finality window).
	FinalizedDebounceDepthMultiplier *float64 `yaml:"finalizedDebounceDepthMultiplier,omitempty" json:"finalizedDebounceDepthMultiplier,omitempty"`

	// BlockUnavailableDelayMultiplier scales the EMA-estimated block time to derive the
	// retry delay when the requested data isn't available yet (ErrUpstreamBlockUnavailable
	// or an empty/missing-data point-lookup). When the dynamic block time is known, the
	// delay is blockTime * this multiplier. Falls back to the static
	// RetryPolicyConfig.EmptyResultDelay when block time is not yet available. Default: 1.0.
	BlockUnavailableDelayMultiplier *float64 `yaml:"blockUnavailableDelayMultiplier,omitempty" json:"blockUnavailableDelayMultiplier,omitempty"`

	// IdempotentTransactionBroadcast enables idempotency handling for eth_sendRawTransaction.
	// When enabled (default), "already known" and verified "nonce too low" errors are converted
	// to success responses with the transaction hash. This allows failsafe policies (retry/hedge)
	// to work safely with transaction broadcasting.
	// Set to false to disable this behavior and return raw upstream errors.
	IdempotentTransactionBroadcast *bool `yaml:"idempotentTransactionBroadcast,omitempty" json:"idempotentTransactionBroadcast,omitempty"`

	// EmptyResultConfidence sets how confirmed a concrete numeric block must be for an
	// absent/unverified-empty point-lookup result to be treated as retryable missing-data,
	// versus a truthful "not yet produced/confirmed" empty returned without retrying.
	// Applies when the RetryEmpty directive is on; tags and block-hash lookups never
	// qualify, and it fails open when the head is unknown.
	//   - blockHead (default): retry empties for blocks at/below the latest head; a
	//     block above the head isn't produced yet → return the empty truthfully.
	//   - finalizedBlock: stricter — only retry empties for blocks at/below the
	//     finalized head; an unfinalized block's empty is treated as not-yet-confirmed.
	EmptyResultConfidence AvailbilityConfidence `yaml:"emptyResultConfidence,omitempty" json:"emptyResultConfidence,omitempty"`

	// ShortCircuitFutureBlocks returns null for a numbered eth_getBlockByNumber
	// above the highest latest head across every upstream of the network
	// (regardless of selection policy, tier or syncing state), without
	// dispatching it; it never fires while any upstream's head is unknown.
	// Clients that poll the next block by number otherwise walk every routed
	// upstream on each poll.
	// The head is what the state poller and head subscriptions last reported, so
	// a block an upstream produced since then gets null until eRPC sees it: only
	// enable it where heads arrive promptly (e.g. over WebSocket).
	ShortCircuitFutureBlocks *bool `yaml:"shortCircuitFutureBlocks,omitempty" json:"shortCircuitFutureBlocks,omitempty"`

	// SafeBlockSource is an upstream id/tag selector for standard JSON-RPC
	// requests carrying the `safe` block tag. Matching upstreams define and
	// serve `safe`; empty (without an inherited network default) keeps existing
	// provider-defined routing. This does not affect eth_query* or gRPC Query.
	SafeBlockSource string `yaml:"safeBlockSource,omitempty" json:"safeBlockSource,omitempty"`

	// Deprecated: replaced by EmptyResultConfidence (blockHead). Retained as a yaml-only
	// key so existing configs keep loading; SetDefaults warns and ignores it. The old
	// numeric distance band is gone — use emptyResultConfidence instead.
	MaxFutureBlockRetryDistance *int64 `yaml:"maxFutureBlockRetryDistance,omitempty" json:"-"`
}

// EvmChainTrackerConfig sizes the window a chain tracker holds.
type EvmChainTrackerConfig struct {
	// ReorgWindow is the floor of the window in blocks, the window of group
	// trackers, and the deepest reorg a tracker walks and replays (default
	// 32). Raise it for deep-reorg chains (e.g. polygon 256).
	ReorgWindow int `yaml:"reorgWindow,omitempty" json:"reorgWindow,omitempty"`
	// MaxBackfill is how much chain time, compared on header timestamps, the
	// network-wide tracker holds for resumable taps (default 5m).
	MaxBackfill Duration `yaml:"maxBackfill,omitempty" json:"maxBackfill,omitempty" tstype:"Duration"`
}

// EvmVirtualFiltersConfig configures eRPC-managed virtual EVM filters.
//
// When enabled, eRPC manages filter definitions and cursors in SharedStateRegistry
// (Redis across replicas, in-process map locally) instead of forwarding stateful
// filter RPCs to a single node. Empty polls short-circuit in memory with zero
// downstream calls; new blocks are served through the network's normal cache and
// multi-upstream eth_getLogs / eth_getBlockByNumber pipeline.
type EvmVirtualFiltersConfig struct {
	// Enabled turns on eRPC-managed virtual filters on this network (default false).
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Ttl is the sliding idle expiration of a filter cursor in shared state
	// (default 5m, matching go-ethereum).
	Ttl Duration `yaml:"ttl,omitempty" json:"ttl,omitempty" tstype:"Duration"`
	// MaxBlockSpan caps how many blocks a single eth_getFilterChanges poll
	// advances in one call (default 1000). A filter that fell further behind
	// catches up smoothly across subsequent polls.
	MaxBlockSpan int64 `yaml:"maxBlockSpan,omitempty" json:"maxBlockSpan,omitempty"`
	// ReorgWindow caps how many blocks back eth_getFilterChanges walks when a
	// cursor's recorded block hash diverges from the canonical chain (default
	// matches evm.chainTracker.reorgWindow, 32).
	ReorgWindow int `yaml:"reorgWindow,omitempty" json:"reorgWindow,omitempty"`
	// FollowCacheHead clamps virtual filter target heads to the network's
	// head-aware cache connector (CacheHead) while fresh, so steady-state
	// polls stay inside the cache's live window instead of overshooting into
	// upstreams. Nil/true: enabled when a CacheHead exists; false: track the
	// network's served tip directly.
	FollowCacheHead *bool `yaml:"followCacheHead,omitempty" json:"followCacheHead,omitempty"`
}

// EvmServedTipConfig controls how the network derives the "latest"/"finalized"
// block it advertises (and enforces) from its upstreams.
//
// Both axes use one rule: among the eligible (selection-policy), non-syncing
// upstreams, only the best voter rank present votes (live, then benched, then
// static-capped, then benched and static-capped), and the served block is the
// highest one at least Quorum of those voters already have. The health
// tracker benches an upstream whose head stopped moving while another kept
// advancing, until it catches up again. "finalized" never steps back below a
// block already served, by this instance or (network-wide, through shared
// state) by another, while a voter here still reports it finalized.
type EvmServedTipConfig struct {
	// Quorum is how many eligible upstreams must already have a block before it
	// is served: an integer >= 1, or "majority" (floor(N/2)+1 of N). Unset
	// uses DefaultServedTipQuorum (2). A ballot with fewer voters than the
	// quorum serves the block all of them have.
	Quorum ServedTipQuorum `yaml:"quorum,omitempty" json:"quorum,omitempty" tstype:"number | 'majority'"`

	// GuaranteedMethods lists method name patterns (glob; e.g. "trace_*",
	// "debug_traceBlockByNumber") whose supporting-upstream subset must be able to
	// serve the advertised latest. For a request on a matching method, "latest"
	// resolves against the majority of only the upstreams that support it
	// (membership auto-detected via ShouldHandleMethod — no per-upstream config).
	// Empty means only the global ballot is computed.
	GuaranteedMethods []string `yaml:"guaranteedMethods,omitempty" json:"guaranteedMethods,omitempty"`

	// GuaranteedFor lists upstream SELECTORS (id or tag glob — the same
	// vocabulary as use-upstream and consensus.requiredParticipants, e.g.
	// "type:internal") whose group must be able to serve the advertised tip.
	// For each selector the tip is clamped down to that group's OWN majority,
	// exactly as GuaranteedMethods clamps to a method's supporting set. The
	// clamp is a group MAJORITY, not a group minimum, so one stuck member
	// cannot pin the network; an empty group constrains nothing.
	GuaranteedFor []string `yaml:"guaranteedFor,omitempty" json:"guaranteedFor,omitempty"`

	// MaxRegressionBlocks is how far below the corroborated LIVE upstream head
	// (the second-highest live head) the finalized pick may fall before it is
	// treated as a poisoned ballot rather than as reality. While a pick is
	// below that bound the network keeps serving its last corroborated pick
	// (in-process, for at most one minute, then it fails open and serves the
	// pick as computed). 0 uses DefaultToleratedBlockHeadRollback (1024) - the
	// same rollback tolerance the state poller and health tracker apply to a
	// retreating head - widened to twice the lane's typical finality step
	// (the lower median of its last eight finalized advances), so a chain
	// that finalizes in larger batches does not hold when one voter lags a
	// batch. -1 disables the regression guard entirely; no other negative
	// value is accepted.
	MaxRegressionBlocks int64 `yaml:"maxRegressionBlocks,omitempty" json:"maxRegressionBlocks,omitempty"`

	// FollowCacheHead lowers the "latest" a network-wide read takes to the
	// cache's newest block while the cache would serve it, and keeps its
	// "finalized" at or below it: the newest block of the first realtime
	// cache policy, with a TTL, on a head-aware connector (the grpc driver)
	// that serves eth_getBlockByNumber("latest") for this network, as long as
	// that policy's realtime TTL admits its age. eth_blockNumber, latest
	// blocks and tag interpolation then name a block the cache already holds,
	// so follow-up reads of it hit the cache. Older or unknown: reads take
	// the chain tracker's head. It never raises latest, and holds it at the
	// value last served for at most one TTL rather than step back. The chain
	// tracker, its pins and reorg handling, and every stream (newHeads, gRPC,
	// taps) never see it.
	FollowCacheHead bool `yaml:"followCacheHead,omitempty" json:"followCacheHead,omitempty"`
}

// ShortCircuitFutureBlocksEnabled reports whether a numbered eth_getBlockByNumber
// above every upstream's head returns null without dispatching. Nil-receiver
// safe.
func (c *EvmNetworkConfig) ShortCircuitFutureBlocksEnabled() bool {
	return c != nil && c.ShortCircuitFutureBlocks != nil && *c.ShortCircuitFutureBlocks
}

// ServedTipQuorum is the network's configured served-tip quorum (zero = the
// default). Nil-receiver safe.
func (c *EvmNetworkConfig) ServedTipQuorum() ServedTipQuorum {
	if c == nil || c.ServedTip == nil {
		return 0
	}
	return c.ServedTip.Quorum
}

// PollCadence is the head poll debounce at blockTime: blockTime ×
// dynamicBlockTimeDebounceMultiplier, the default for an unset or
// non-positive multiplier. Nil-receiver safe.
func (c *EvmNetworkConfig) PollCadence(blockTime time.Duration) time.Duration {
	mult := DefaultDynamicBlockTimeDebounceMultiplier
	if c != nil && c.DynamicBlockTimeDebounceMultiplier != nil && *c.DynamicBlockTimeDebounceMultiplier > 0 {
		mult = *c.DynamicBlockTimeDebounceMultiplier
	}
	return time.Duration(float64(blockTime) * mult)
}

// EvmIntegrityConfig is deprecated. Use DirectiveDefaultsConfig for validation settings.
type EvmIntegrityConfig struct {
	// @deprecated: use DirectiveDefaults.EnforceHighestBlock
	EnforceHighestBlock *bool `yaml:"enforceHighestBlock,omitempty" json:"enforceHighestBlock"`
	// @deprecated: use DirectiveDefaults.EnforceGetLogsBlockRange
	EnforceGetLogsBlockRange *bool `yaml:"enforceGetLogsBlockRange,omitempty" json:"enforceGetLogsBlockRange"`
	// @deprecated: use DirectiveDefaults.EnforceNonNullTaggedBlocks
	EnforceNonNullTaggedBlocks *bool `yaml:"enforceNonNullTaggedBlocks,omitempty" json:"enforceNonNullTaggedBlocks"`
}

// EvalScope picks the grain at which the selection policy evaluates AND
// at which the health tracker stores per-upstream metrics. One knob
// covers what `evalPerMethod` + `evalPerFinality` used to cover as two
// bools — and pulls the tracker's metric grain in lockstep so a
// predicate like `errorRateAbove(0.5)` in a (method, finality)-grained
// slot sees genuinely (method, finality)-specific error rate, not the
// per-method aggregate.
//
// Values are kebab-case strings so they round-trip through YAML / JSON
// / Go enum literals cleanly. The TS SDK exports the same names in
// CAPITAL_SNAKE_CASE with these same string values, so `evalScope:
// NETWORK` in a TS config and `evalScope: network` in a YAML config
// produce identical Go state.
type EvalScope string

const (
	// EvalScopeNetwork — single slot per network. Methods + finalities
	// share. Default. Lowest cardinality + lowest tracker memory.
	EvalScopeNetwork EvalScope = "network"
	// EvalScopeNetworkMethod — slot per (network, method). Finalities
	// share. Useful when one upstream is fast on `eth_call` but slow on
	// `trace_filter`.
	EvalScopeNetworkMethod EvalScope = "network-method"
	// EvalScopeNetworkFinality — slot per (network, finality). Methods
	// share. Useful when realtime reads weight freshness differently
	// from finalized reads.
	EvalScopeNetworkFinality EvalScope = "network-finality"
	// EvalScopeNetworkMethodFinality — slot per (network, method,
	// finality). Most granular routing. Cardinality scales linearly;
	// each slot's ticker only spins up after the first request for
	// that bucket lands.
	EvalScopeNetworkMethodFinality EvalScope = "network-method-finality"
)

// SelectionPolicyConfig declares the per-network upstream selection policy.
//
// The eval function is JavaScript that receives `upstreams` and `ctx` and
// returns the ordered list of upstreams that should serve traffic for the
// network/method scope. The chainable std-lib (see internal/policy/stdlib)
// provides the building blocks (sortByScore, removeByLag, stickyPrimary,
// probeExcluded, etc.) — see specs/selection-policy/feature.md.
type SelectionPolicyConfig struct {
	EvalInterval Duration `yaml:"evalInterval,omitempty" json:"evalInterval" tstype:"Duration"`
	// EvalScope picks the slot grain — and the matching tracker grain
	// (see `EvalScope` doc). Default `network` (one slot per network).
	// Tighter scopes let predicates like `errorRateAbove(0.5)` see
	// genuinely (method, finality)-specific health.
	EvalScope EvalScope `yaml:"evalScope,omitempty" json:"evalScope" tstype:"EvalScope | \"network\" | \"network-method\" | \"network-finality\" | \"network-method-finality\""`
	// EvalPerMethod is a config-load-time alias that translates to
	// EvalScope. Pointer-typed so SetDefaults can distinguish "key
	// absent" (nil) from "key explicitly false". Niled out after
	// translation — the engine + downstream code only ever consult
	// EvalScope. Kept out of the public TS surface (`tstype:"-"`); the
	// canonical knob is `evalScope`.
	EvalPerMethod *bool `yaml:"evalPerMethod,omitempty" json:"evalPerMethod,omitempty" tstype:"-"`
	// EvalPerFinality — same shape and translation behavior as
	// EvalPerMethod, for the finality axis.
	EvalPerFinality *bool `yaml:"evalPerFinality,omitempty" json:"evalPerFinality,omitempty" tstype:"-"`
	// EvalPerBoundary scopes selection-policy evaluation by block-availability
	// "lane" — the set of upstreams whose configured block range can actually
	// serve the request's block. Unlike EvalPerMethod / EvalPerFinality this is
	// deliberately NOT folded into EvalScope: it must not change the
	// health-tracker grain (boundary is a decision/pool axis, not a metrics
	// axis), so the engine reads it directly as an orthogonal slot dimension.
	// When on, a request whose block excludes some upstream is evaluated
	// against a lane-scoped pool — an upstream that cannot serve the range is
	// absent from the pool (a capability fact), distinct from the policy's
	// soft health-based deprioritization. Default off. Pointer-typed so a
	// future SetDefaults can distinguish "absent" from "explicitly false".
	EvalPerBoundary *bool    `yaml:"evalPerBoundary,omitempty" json:"evalPerBoundary,omitempty" tstype:"boolean"`
	EvalTimeout     Duration `yaml:"evalTimeout,omitempty" json:"evalTimeout" tstype:"Duration"`
	// EvalFunc is the per-tick evaluation function. In YAML it's a JS
	// source string; in TS configs it's a real arrow function compiled
	// into `CompiledProgram` at config load.
	// Signature: `(upstreams, ctx) => Upstream[]`.
	// See specs/selection-policy/feature.md for the stdlib reference.
	EvalFunc string `yaml:"evalFunc,omitempty" json:"evalFunc" tstype:"SelectionPolicyEvalFunction | string"`

	// DisableTickerForTest skips spawning the per-slot ticker goroutine.
	// Tests that don't need background re-eval set this to avoid
	// accumulating goroutines across hundreds of sub-tests + the per-tick
	// JS overhead that pushes the race-detector CI past budget. Tests
	// that need to step the engine call `policy.TickForTest` instead.
	DisableTickerForTest bool `yaml:"-" json:"-"`

	// CompiledProgram is set by SetDefaults/Validate; never marshalled.
	CompiledProgram *sobek.Program `yaml:"-" json:"-"`
	// EvalFuncOriginal preserves the source for diagnostics + tooling.
	EvalFuncOriginal string `yaml:"-" json:"-"`

	// LegacySelectionPolicy stashes deprecated `evalFunction` / resample*
	// keys captured at config-load time. The legacy translator wraps
	// the legacy eval function into a modern `Eval` and emits warnings.
	// Never serialized.
	LegacySelectionPolicy *LegacySelectionPolicyFields `yaml:"-" json:"-"`
}

// LegacySelectionPolicyFields mirrors the deprecated keys that used to
// live on SelectionPolicyConfig. None survive translation.
type LegacySelectionPolicyFields struct {
	EvalFunction     string   `yaml:"evalFunction,omitempty"`
	ResampleExcluded bool     `yaml:"resampleExcluded,omitempty"`
	ResampleInterval Duration `yaml:"resampleInterval,omitempty"`
	ResampleCount    int      `yaml:"resampleCount,omitempty"`
}

// UnmarshalYAML captures legacy selectionPolicy keys (`evalFunction`,
// resampleExcluded, resampleInterval, resampleCount) into
// LegacySelectionPolicy for the post-decode translator hook.
func (s *SelectionPolicyConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type canonicalSelectionPolicyConfig SelectionPolicyConfig
	type shadow struct {
		canonicalSelectionPolicyConfig `yaml:",inline"`
		LegacySelectionPolicyFields    `yaml:",inline"`
	}
	var sh shadow
	if err := unmarshal(&sh); err != nil {
		return err
	}
	*s = SelectionPolicyConfig(sh.canonicalSelectionPolicyConfig)
	if sh.LegacySelectionPolicyFields != (LegacySelectionPolicyFields{}) {
		lf := sh.LegacySelectionPolicyFields
		s.LegacySelectionPolicy = &lf
	}
	return nil
}

type AuthType string

const (
	AuthTypeSecret   AuthType = "secret"
	AuthTypeDatabase AuthType = "database"
	AuthTypeJwt      AuthType = "jwt"
	AuthTypeSiwe     AuthType = "siwe"
	AuthTypeNetwork  AuthType = "network"
)

type AuthConfig struct {
	Strategies []*AuthStrategyConfig `yaml:"strategies" json:"strategies" tstype:"TsAuthStrategyConfig[]"`
}

type AuthStrategyConfig struct {
	// Name identifies this strategy for operator logic that keys on which
	// strategy authenticated the caller (e.g. consensus.customPolicy evals
	// compare ctx.user.auth). Optional; unnamed strategies stamp "" on the
	// user. Never accepted from client-controlled input — only this config
	// field (feature §4.3).
	Name string `yaml:"name,omitempty" json:"name,omitempty"`

	IgnoreMethods   []string `yaml:"ignoreMethods,omitempty" json:"ignoreMethods,omitempty"`
	AllowMethods    []string `yaml:"allowMethods,omitempty" json:"allowMethods,omitempty"`
	RateLimitBudget string   `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget,omitempty"`
	// AllowClientDirectives, if set, overrides the project-level
	// `allowClientDirectives` pattern for users authenticated by THIS strategy.
	// Same wildcard syntax as the project-level field ("*" = all, "" = none).
	//
	// Client directives (`X-ERPC-*` headers) are powerful per-request overrides —
	// e.g. pinning an upstream bypasses the selection policy, and skipping the
	// cache multiplies upstream load — so operators exposing erpc directly to
	// untrusted callers typically deny them project-wide and re-enable them only
	// for trusted strategies:
	//
	//	allowClientDirectives: ""      # project default: nobody
	//	auth.strategies[0].allowClientDirectives: "*"   # this strategy: everything
	//
	// Left unset the caller inherits the project-level pattern, so existing
	// configs are unaffected. The capability is attached to the user by the
	// strategy that authenticated them, which means it can never be granted by
	// `trustUserIdHeader` (that path sets only Id — see
	// NormalizedRequest.SetUserFromTrustedHeader).
	AllowClientDirectives *string `yaml:"allowClientDirectives,omitempty" json:"allowClientDirectives,omitempty"`

	Type     AuthType                `yaml:"type" json:"type" tstype:"TsAuthType"`
	Network  *NetworkStrategyConfig  `yaml:"network,omitempty" json:"network,omitempty"`
	Secret   *SecretStrategyConfig   `yaml:"secret,omitempty" json:"secret,omitempty"`
	Database *DatabaseStrategyConfig `yaml:"database,omitempty" json:"database,omitempty"`
	Jwt      *JwtStrategyConfig      `yaml:"jwt,omitempty" json:"jwt,omitempty"`
	Siwe     *SiweStrategyConfig     `yaml:"siwe,omitempty" json:"siwe,omitempty"`
}

type SecretStrategyConfig struct {
	Id    string `yaml:"id" json:"id"`
	Value string `yaml:"value" json:"value"`
	// RateLimitBudget, if set, is applied to the authenticated user from this strategy
	RateLimitBudget string `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget,omitempty"`
}

// custom json marshaller to redact the secret value
func (s *SecretStrategyConfig) MarshalJSON() ([]byte, error) {
	return sonic.Marshal(map[string]string{
		"value": "REDACTED",
	})
}

func (s *SecretStrategyConfig) MarshalYAML() (interface{}, error) {
	return map[string]string{
		"id":              s.Id,
		"value":           "REDACTED",
		"rateLimitBudget": s.RateLimitBudget,
	}, nil
}

type DatabaseStrategyConfig struct {
	Connector *ConnectorConfig             `yaml:"connector" json:"connector"`
	Cache     *DatabaseStrategyCacheConfig `yaml:"cache,omitempty" json:"cache,omitempty"`
	Retry     *DatabaseRetryConfig         `yaml:"retry,omitempty" json:"retry,omitempty"`
	FailOpen  *DatabaseFailOpenConfig      `yaml:"failOpen,omitempty" json:"failOpen,omitempty"`
	MaxWait   Duration                     `yaml:"maxWait,omitempty" json:"maxWait" tstype:"Duration"`
}

type DatabaseStrategyCacheConfig struct {
	TTL         *time.Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	MaxSize     *int64         `yaml:"maxSize,omitempty" json:"maxSize,omitempty"`
	MaxCost     *int64         `yaml:"maxCost,omitempty" json:"maxCost,omitempty"`
	NumCounters *int64         `yaml:"numCounters,omitempty" json:"numCounters,omitempty"`
}

type DatabaseRetryConfig struct {
	MaxAttempts int      `yaml:"maxAttempts,omitempty" json:"maxAttempts"`
	BaseBackoff Duration `yaml:"baseBackoff,omitempty" json:"baseBackoff" tstype:"Duration"`
}

type DatabaseFailOpenConfig struct {
	Enabled         bool   `yaml:"enabled" json:"enabled"`
	UserId          string `yaml:"userId,omitempty" json:"userId"`
	RateLimitBudget string `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget,omitempty"`
}

type JwtStrategyConfig struct {
	AllowedIssuers                  []string            `yaml:"allowedIssuers" json:"allowedIssuers"`
	AllowedAudiences                []string            `yaml:"allowedAudiences" json:"allowedAudiences"`
	AllowedAlgorithms               []string            `yaml:"allowedAlgorithms" json:"allowedAlgorithms"`
	RequiredClaims                  []string            `yaml:"requiredClaims" json:"requiredClaims"`
	ClaimMatchers                   map[string][]string `yaml:"claimMatchers,omitempty" json:"claimMatchers,omitempty"`
	VerificationKeys                map[string]string   `yaml:"verificationKeys,omitempty" json:"verificationKeys,omitempty"`
	VerificationJwksUrl             string              `yaml:"verificationJwksUrl,omitempty" json:"verificationJwksUrl,omitempty"`
	VerificationJwksRefreshInterval Duration            `yaml:"verificationJwksRefreshInterval,omitempty" json:"verificationJwksRefreshInterval" tstype:"Duration"`
	// Skipping TLS verification is an explicit operator opt-in for the JWKS
	// fetch, not a hardcoded bypass.
	//nolint:gosec
	VerificationJwksTlsInsecureSkipVerify bool `yaml:"verificationJwksTlsInsecureSkipVerify,omitempty" json:"verificationJwksTlsInsecureSkipVerify,omitempty"`
	// RateLimitBudgetClaimName is the JWT claim name that, if present,
	// will be used to set the per-user RateLimitBudget override.
	// Defaults to "rlm".
	RateLimitBudgetClaimName string `yaml:"rateLimitBudgetClaimName,omitempty" json:"rateLimitBudgetClaimName,omitempty"`
}

type SiweStrategyConfig struct {
	AllowedDomains []string `yaml:"allowedDomains" json:"allowedDomains"`
	// RateLimitBudget, if set, is applied to the authenticated user
	RateLimitBudget string `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget,omitempty"`
}

type NetworkStrategyConfig struct {
	AllowedIPs     []string `yaml:"allowedIPs" json:"allowedIPs"`
	AllowedCIDRs   []string `yaml:"allowedCIDRs" json:"allowedCIDRs"`
	AllowLocalhost bool     `yaml:"allowLocalhost" json:"allowLocalhost"`
	TrustedProxies []string `yaml:"trustedProxies" json:"trustedProxies"`
	// RateLimitBudget, if set, is applied to the authenticated user (client IP)
	RateLimitBudget string `yaml:"rateLimitBudget,omitempty" json:"rateLimitBudget,omitempty"`
	IPAsUser        bool   `yaml:"ipAsUser,omitempty" json:"ipAsUser,omitempty"`
}

type LabelMode string

const (
	ErrorLabelModeVerbose LabelMode = "verbose"
	ErrorLabelModeCompact LabelMode = "compact"
)

type MetricsConfig struct {
	Enabled          *bool     `yaml:"enabled" json:"enabled"`
	ListenV4         *bool     `yaml:"listenV4" json:"listenV4"`
	HostV4           *string   `yaml:"hostV4" json:"hostV4"`
	ListenV6         *bool     `yaml:"listenV6" json:"listenV6"`
	HostV6           *string   `yaml:"hostV6" json:"hostV6"`
	Port             *int      `yaml:"port" json:"port"`
	ErrorLabelMode   LabelMode `yaml:"errorLabelMode,omitempty" json:"errorLabelMode"`
	HistogramBuckets string    `yaml:"histogramBuckets,omitempty" json:"histogramBuckets"`

	// Customizations is the single knob for shaping /metrics: which metric
	// families are exposed at all, which of their labels survive, and which
	// buckets a histogram uses. Entries are applied by specificity rather than
	// by list order — see MetricsCustomizationConfig.
	//
	//	metrics:
	//	  customizations:
	//	    - subject: "consensus_*"
	//	      action: drop
	//	    - subject: upstream_request_total
	//	      labels:
	//	        - subject: "agent_*"
	//	          action: drop
	//	        - subject: agent_name
	//	          action: keep
	//	    - subject: network_request_duration_seconds
	//	      buckets: [0.05, 0.5, 5]
	Customizations []*MetricsCustomizationConfig `yaml:"customizations,omitempty" json:"customizations,omitempty"`

	// Deprecated: use Customizations with a `labels` list. Kept working so
	// existing configs keep loading; it is desugared onto the same rules as an
	// every-histogram label drop.
	HistogramDropLabels []string `yaml:"histogramDropLabels,omitempty" json:"histogramDropLabels,omitempty"`

	// Deprecated: use Customizations with an exact `subject` and a `labels` list
	// keeping what this metric needs.
	HistogramLabelOverrides map[string][]string `yaml:"histogramLabelOverrides,omitempty" json:"histogramLabelOverrides,omitempty"`

	// Deprecated: use Customizations with a `labels` list. Kept working so
	// existing configs keep loading; it is desugared onto the same rules as an
	// every-counter label drop.
	CounterDropLabels []string `yaml:"counterDropLabels,omitempty" json:"counterDropLabels,omitempty"`

	// Deprecated: use Customizations with an exact `subject` and a `labels` list
	// keeping what this metric needs.
	CounterLabelOverrides map[string][]string `yaml:"counterLabelOverrides,omitempty" json:"counterLabelOverrides,omitempty"`

	// CounterIdleEvictionAfter bounds /metrics cardinality for hot-path
	// counters whose label-sets are keyed by caller-controlled inputs
	// (method, user, agentName, ...). Counter series idle for at least this
	// duration are evicted from the Prometheus registry (DeleteLabelValues)
	// by the health tracker's idle sweep; a series that becomes active again
	// restarts at zero — the same semantics rate()/increase() consumers
	// already handle across process restarts. Defaults to 24h (conservative:
	// only clearly-dead label combinations are released). Set to 0 to
	// disable eviction entirely.
	CounterIdleEvictionAfter *Duration `yaml:"counterIdleEvictionAfter,omitempty" json:"counterIdleEvictionAfter,omitempty"`
}

// MetricCustomizationAction is what a customization entry does to what it
// selects.
type MetricCustomizationAction string

const (
	MetricActionKeep MetricCustomizationAction = telemetry.ActionKeep
	MetricActionDrop MetricCustomizationAction = telemetry.ActionDrop
)

// MetricsCustomizationConfig is one entry of metrics.customizations: a subject
// selecting metric families, and what to do with them.
//
// Overlapping subjects resolve by specificity, not by list order: an exact
// family name beats a prefix, a longer prefix beats a shorter one, and equally
// specific subjects break to the one written later. So "drop consensus_*, keep
// consensus_duration_seconds" means the same thing whichever order it is written
// in.
type MetricsCustomizationConfig struct {
	// Subject selects metric families: an exact name ("upstream_request_total"),
	// a prefix ending in "*" ("consensus_*"), or "*" for every family. The
	// "erpc_" namespace prefix is optional. The Go runtime, process and promhttp
	// collectors are named in full ("go_goroutines") and are subject to the same
	// rules, so `subject: "*", action: drop` drops them too.
	Subject string `yaml:"subject" json:"subject"`

	// Action drops the matched families from /metrics, or keeps them against a
	// broader drop. Omit it to leave exposure alone and only customize labels or
	// buckets.
	//
	// A dropped eRPC family is never registered, so it costs no series and no
	// collection time — but that makes it a startup decision, undone only by a
	// restart. Stock collectors are registered outside eRPC and so are filtered
	// out of the scrape response instead, which shrinks the page without saving
	// collection.
	Action MetricCustomizationAction `yaml:"action,omitempty" json:"action,omitempty" tstype:"'keep' | 'drop'"`

	// Labels projects the matched families' label sets. Same precedence rules as
	// Subject, applied to label names: `agent_*: drop` then `agent_name: keep`
	// drops the group and spares the one label.
	//
	// Dropping a label collapses every series that differed only in it. Counter
	// sums stay correct, but the dimension stops being queryable — check what
	// reads it (billing or attribution pipelines, dashboards) first. Gauges have
	// no projection, because collapsing gauge series would report whichever
	// writer wrote last rather than a coarser number.
	Labels []*MetricLabelCustomizationConfig `yaml:"labels,omitempty" json:"labels,omitempty"`

	// Buckets replaces the bucket boundaries of the matched histograms,
	// overriding both metrics.histogramBuckets and what the metric declares in
	// code. Must be strictly increasing.
	Buckets []float64 `yaml:"buckets,omitempty" json:"buckets,omitempty"`
}

// MetricLabelCustomizationConfig keeps or drops one label, or a "*"-terminated
// group of them, on the families its parent customization matched.
type MetricLabelCustomizationConfig struct {
	Subject string                    `yaml:"subject" json:"subject"`
	Action  MetricCustomizationAction `yaml:"action" json:"action" tstype:"'keep' | 'drop'"`

	// When applies the rule only to series whose value of each named label is
	// one of the listed values, e.g. `{category: [eth_call], network: [evm-a]}`.
	// Values are matched exactly against the label's full value, before any
	// rule drops it, so a key may name a dropped label. A label some series keep
	// stays on the family; series that drop it carry it as "" and collapse
	// together as an unconditional drop collapses them.
	When map[string][]string `yaml:"when,omitempty" json:"when,omitempty"`
}

// TelemetryOptions maps the metrics config onto what the telemetry manager
// needs. telemetry cannot import common (common imports telemetry), so the
// translation lives here.
func (m *MetricsConfig) TelemetryOptions() *telemetry.Options {
	if m == nil {
		return nil
	}
	o := &telemetry.Options{
		HistogramBuckets: m.HistogramBuckets,
		LegacyLabels: telemetry.LegacyLabelConfig{
			HistogramDropLabels:     m.HistogramDropLabels,
			HistogramLabelOverrides: m.HistogramLabelOverrides,
			CounterDropLabels:       m.CounterDropLabels,
			CounterLabelOverrides:   m.CounterLabelOverrides,
		},
	}
	for _, c := range m.Customizations {
		if c == nil {
			continue
		}
		tc := telemetry.Customization{
			Subject: c.Subject,
			Action:  string(c.Action),
			Buckets: c.Buckets,
		}
		for _, l := range c.Labels {
			if l == nil {
				continue
			}
			tc.Labels = append(tc.Labels, telemetry.LabelCustomization{
				Subject: l.Subject,
				Action:  string(l.Action),
				When:    l.When,
			})
		}
		o.Customizations = append(o.Customizations, tc)
	}
	if m.CounterIdleEvictionAfter != nil {
		d := m.CounterIdleEvictionAfter.Duration()
		o.CounterIdleEvictionAfter = &d
	}
	return o
}

// GetProjectConfig returns the project configuration by the specified project ID.
func (c *Config) GetProjectConfig(projectId string) *ProjectConfig {
	for _, project := range c.Projects {
		if project.Id == projectId {
			return project
		}
	}

	return nil
}

func (c *RateLimitRuleConfig) MarshalZerologObject(e *zerolog.Event) {
	e.Str("method", c.Method).
		Uint("maxCount", uint(c.MaxCount)).
		Str("period", c.Period.String()).
		Str("waitTimeMs", fmt.Sprintf("%d", c.WaitTime))
}

// RateLimitStoreConfig defines where rate limit counters are stored
type RateLimitStoreConfig struct {
	Driver         string                `yaml:"driver" json:"driver"` // "redis" | "memory"
	Redis          *RedisConnectorConfig `yaml:"redis,omitempty" json:"redis,omitempty"`
	CacheKeyPrefix string                `yaml:"cacheKeyPrefix,omitempty" json:"cacheKeyPrefix"`
	NearLimitRatio float32               `yaml:"nearLimitRatio,omitempty" json:"nearLimitRatio"`
	// OnFailure decides a request the redis store could not: not connected,
	// erroring, slower than redis.getTimeout, or at its in-flight cap.
	OnFailure RateLimitStoreFailureMode `yaml:"onFailure,omitempty" json:"onFailure,omitempty"`
	// LocalLimitFactor scales every maxCount for the in-process limiter that
	// onFailure: local decides with. It counts this replica only, so set it
	// near 1/replicas. Required for local; must be > 0 and <= 1.
	LocalLimitFactor float64 `yaml:"localLimitFactor,omitempty" json:"localLimitFactor,omitempty"`
}

// RateLimitStoreFailureMode is what a redis-backed budget does with a request
// its store could not decide.
type RateLimitStoreFailureMode string

const (
	// RateLimitStoreFailureAllow (default) admits the request.
	RateLimitStoreFailureAllow RateLimitStoreFailureMode = "allow"
	// RateLimitStoreFailureDeny rejects the request as rate limited.
	RateLimitStoreFailureDeny RateLimitStoreFailureMode = "deny"
	// RateLimitStoreFailureLocal decides it with an in-process limiter that
	// counts every request, at maxCount × localLimitFactor.
	RateLimitStoreFailureLocal RateLimitStoreFailureMode = "local"
)

// CachePartitionKey builds the JSON-RPC cache partition key.
// Empty suffix keeps {networkId}:{ref}; a set suffix yields {networkId}:{suffix}:{ref}.
// ':' and '\' inside suffix and ref are backslash-escaped so those segments
// cannot be re-split into a different pair — an unsuffixed ref "systx:foo"
// must not share a key with suffix "systx" and ref "foo". Segments without
// those bytes are unchanged, including ordinary block numbers and the
// reverse-index wildcard "*".
//
// Network ids are not escaped in the common case: every id contains ':', and
// escaping them would orphan every historical unsuffixed key. The remaining
// collision is a suffixed key whose networkId+":"+suffix is itself a valid
// network id — svm:<cluster> plus suffix "bar" is the unsuffixed key of
// svm:<cluster>:bar. Only that case escapes the network id's colons. EVM ids
// (evm:<digits>) cannot grow a valid extra segment, so their suffixed keys
// stay byte-for-byte.
func CachePartitionKey(networkId, suffix, ref string) string {
	ref = escapePartitionSegment(ref)
	if suffix == "" {
		return networkId + ":" + ref
	}
	if _, ok := util.CanonicalNetworkId(networkId + ":" + suffix); ok {
		networkId = escapePartitionSegment(networkId)
	}
	return networkId + ":" + escapePartitionSegment(suffix) + ":" + ref
}

// escapePartitionSegment backslash-escapes ':' and '\'. Other bytes are copied
// unchanged so historical keys stay put.
func escapePartitionSegment(s string) string {
	if !strings.ContainsAny(s, `:\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 1)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', ':':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// IsPartitionSegment reports whether s is one partition-key segment as
// escapePartitionSegment writes it: no bare ':' and no dangling '\'. Connectors
// that expand the trailing '*' of a CachePartitionKey match it against one
// segment, so "evm:1:*" reads ref "5" but not suffix "systx" plus ref "5".
func IsPartitionSegment(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ':':
			return false
		case '\\':
			i++
			if i == len(s) {
				return false
			}
		}
	}
	return true
}

func (c *NetworkConfig) NetworkId() string {
	if c.Architecture == "" {
		return ""
	}

	switch c.Architecture {
	case ArchitectureEvm:
		if c.Evm == nil {
			return ""
		}
		return util.EvmNetworkId(c.Evm.ChainId)
	case ArchitectureSvm:
		if c.Svm == nil || c.Svm.Cluster == "" {
			return ""
		}
		return util.SvmNetworkId(c.Svm.Chain, c.Svm.Cluster)
	default:
		return ""
	}
}

// tsFunctionSentinelPrefix marks a SelectionPolicy.EvalFunc whose actual
// implementation lives as a real sobek function in `globalThis.__erpcFns`
// (populated by running `Config.UserScript` inside the policy-engine pool
// runtime). The suffix is the function's lookup id. Sentinels NEVER hit
// `sobek.Compile` and the function is never stringified — when the engine
// needs to evaluate, it pulls the runtime-native function out of the
// registry and calls it directly. This preserves closures + module-level
// helpers that the user wrote in the TS config alongside the function.
const tsFunctionSentinelPrefix = "__ts_fn__:"

// tsLoaderWalker is JS that runs INSIDE the user script. After the user's
// `createConfig(...)` builds the default export, the walker:
//
//   - assigns a stable sequential id to each function-typed leaf
//     in the default export's object tree;
//   - registers that function on `globalThis.__erpcFns[id]` so the
//     engine can look it up natively in this runtime;
//   - stamps `fn.__erpcFnId = id` on the function value so the
//     LOAD-time JSON.stringify replacer can substitute the sentinel
//     string `"__ts_fn__:<id>"` into the serialized form (which then
//     becomes the value of `SelectionPolicyConfig.EvalFunc` in Go).
//
// The walk is order-deterministic, so the same user script produces the
// same ids in every pool runtime that subsequently runs it. That's what
// keeps the load-time sentinel ids and the pool-runtime registry ids in
// lockstep without sharing state across runtimes.
const tsLoaderWalker = `
;(function () {
  if (!globalThis.__erpcFns) globalThis.__erpcFns = {};
  var __counter = 0;
  function walk(node) {
    if (!node) return;
    if (Array.isArray(node)) {
      for (var i = 0; i < node.length; i++) walk(node[i]);
      return;
    }
    if (typeof node !== 'object') return;
    for (var k in node) {
      if (!Object.prototype.hasOwnProperty.call(node, k)) continue;
      var v = node[k];
      if (typeof v === 'function') {
        var id = 'fn_' + (__counter++);
        globalThis.__erpcFns[id] = v;
        try { Object.defineProperty(v, '__erpcFnId', { value: id, enumerable: false, configurable: true, writable: false }); } catch (_) {}
      } else if (v && typeof v === 'object') {
        walk(v);
      }
    }
  }
  if (typeof exports !== 'undefined' && exports && exports.default) {
    walk(exports.default);
  }
})();
`

// loadConfigFromTypescript compiles the user's TS/JS config and produces
// (a) the decoded Config struct, with each function-typed leaf replaced
// by a `__ts_fn__:<id>` sentinel string in the corresponding string field
// (e.g. `SelectionPolicyConfig.EvalFunc`); and (b) a compiled *sobek.Program
// of the user's whole script, attached to `cfg.UserScript`.
//
// The policy-engine runtime pool runs `cfg.UserScript` once per acquired
// runtime (via the primer). That evaluates the user's helpers + imports
// natively in the runtime AND populates `globalThis.__erpcFns` with the
// real function values. At per-tick eval time, the engine looks up the
// function in that registry and invokes it directly — no `.toString()`,
// no `sobek.Compile`, no JSON-string round-trip.
//
// This means closures, imports, and module-level helpers in the user's
// TS file flow naturally into the evalFunc:
//
//	const weights = { hot: { errorRate: 8 }, cold: { errorRate: 4 } };
//	selectionPolicy: { evalFunc: (u, ctx) => u.sortByScore((u) => weights[u.id] || PREFER_FASTEST) }
//
// works as written, because `weights` exists in the same module scope
// as the function in every pool runtime.
//
// Non-function fields still flow through JSON+YAML so the existing
// `UnmarshalYAML` hooks (strict-schema validation, back-compat shadows
// for `routing:` / `group:` / `cohort:`) keep firing identically to the
// .yaml path.
func loadConfigFromTypescript(filename string) (*Config, error) {
	jsSource, err := CompileTypeScript(filename)
	if err != nil {
		return nil, err
	}

	// Append the walker so it runs in EVERY runtime that evaluates this
	// program — including the temp runtime used here AND each policy-
	// engine pool runtime later (via primer.RunProgram). Same source =
	// same deterministic id assignment, so the sentinel ids encoded into
	// the Config struct line up with the registry the pool builds.
	wrapped := jsSource + "\n" + tsLoaderWalker
	userScript, err := sobek.Compile(filename, wrapped, false)
	if err != nil {
		return nil, fmt.Errorf("compile ts config: %w", err)
	}

	// Run once in a temp runtime to (a) walk the default export and (b)
	// pull out the non-function fields. The temp runtime is discarded
	// after this; the pool will recreate the same state via the primer.
	runtime, err := NewRuntime()
	if err != nil {
		return nil, err
	}
	if _, err := runtime.VM().RunProgram(userScript); err != nil {
		return nil, err
	}

	defaultExport := runtime.Exports().Get("default")
	if defaultExport == nil || sobek.IsUndefined(defaultExport) || sobek.IsNull(defaultExport) {
		return nil, fmt.Errorf("config object must be default exported from TypeScript code AND must be the last statement in the file")
	}

	// JSON.stringify with a replacer that converts each function value
	// to its `__ts_fn__:<id>` sentinel string (the walker stamped
	// `__erpcFnId` on the function). NO `.toString()` is involved —
	// the function lives on as a real sobek value in `__erpcFns`, and
	// the sentinel is just a lookup key.
	if err := runtime.VM().GlobalObject().Set("__erpcConfigToMarshal", defaultExport); err != nil {
		return nil, fmt.Errorf("ts config marshal setup: %w", err)
	}
	defer func() {
		_ = runtime.VM().GlobalObject().Delete("__erpcConfigToMarshal")
	}()
	jsonValue, err := runtime.VM().RunString(`
		JSON.stringify(__erpcConfigToMarshal, (k, v) => {
			if (typeof v === 'function') {
				if (v.__erpcFnId) return ` + "`" + tsFunctionSentinelPrefix + `${v.__erpcFnId}` + "`" + `;
				// Function the walker didn't catch (orphaned reference,
				// inside an Array.prototype method, etc.). Fall through
				// to undefined so JSON.stringify omits it rather than
				// emitting a function-as-string blob.
				return undefined;
			}
			return v;
		})
	`)
	if err != nil {
		return nil, fmt.Errorf("ts config json-stringify: %w", err)
	}
	if jsonValue == nil || sobek.IsUndefined(jsonValue) || sobek.IsNull(jsonValue) {
		return nil, fmt.Errorf("config default export serialized to null/undefined")
	}
	jsonBytes := []byte(jsonValue.String())

	// yaml.v3 accepts JSON (it's a subset of YAML) AND runs all
	// UnmarshalYAML hooks during decode. Strict-decode so typos in TS
	// configs surface the same way they do in YAML configs.
	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(jsonBytes))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("ts config decode: %w", err)
	}

	// Attach the compiled program — the policy engine's pool primer will
	// run it once per acquired runtime to rebuild `__erpcFns` natively.
	cfg.UserScript = userScript

	return &cfg, nil
}

// IsTSFunctionSentinel reports whether a SelectionPolicyConfig.EvalFunc
// string carries a TS-loader sentinel pointing into `globalThis.__erpcFns`
// (as opposed to a YAML-style JS source string the engine should compile).
func IsTSFunctionSentinel(s string) bool {
	return strings.HasPrefix(s, tsFunctionSentinelPrefix)
}

// TSFunctionSentinelID extracts the `__erpcFns` lookup id from a sentinel
// EvalFunc value. Caller-checks `IsTSFunctionSentinel` first.
func TSFunctionSentinelID(s string) string {
	return strings.TrimPrefix(s, tsFunctionSentinelPrefix)
}
