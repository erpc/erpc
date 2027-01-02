package common

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog/log"
)

// MatchFinalities checks if two finality arrays match.
// Empty arrays (nil or len=0) match any finality.
func MatchFinalities(finalities1, finalities2 []DataFinalityState) bool {
	// If either is empty, they match any finality
	if len(finalities1) == 0 || len(finalities2) == 0 {
		return true
	}

	// Check if there's any overlap between the two arrays
	for _, f1 := range finalities1 {
		for _, f2 := range finalities2 {
			if f1 == f2 {
				return true
			}
		}
	}
	return false
}

type connectorScope string

const (
	connectorScopeSharedState connectorScope = "shared-state"
	connectorScopeCache       connectorScope = "cache"
	connectorScopeAuth        connectorScope = "auth"
)

// DefaultOptions is used to pass env-provided or args-provided options to the config defaults initializer
type DefaultOptions struct {
	Endpoints []string
}

func (c *Config) SetDefaults(opts *DefaultOptions) error {
	if err := c.ResolveSharedRefs(); err != nil {
		return err
	}
	if c.LogLevel == "" {
		c.LogLevel = "INFO"
	}
	if c.ClusterKey == "" {
		c.ClusterKey = "erpc-default"
	}
	if c.Server == nil {
		c.Server = &ServerConfig{}
	}
	if err := c.Server.SetDefaults(); err != nil {
		return err
	}
	if c.HealthCheck == nil {
		c.HealthCheck = &HealthCheckConfig{}
	}
	if err := c.HealthCheck.SetDefaults(); err != nil {
		return err
	}
	if c.Tracing != nil {
		if err := c.Tracing.SetDefaults(); err != nil {
			return err
		}
	}

	if c.Database != nil {
		if err := c.Database.SetDefaults(c.ClusterKey); err != nil {
			return err
		}
	}
	if c.Mesh != nil {
		if err := c.Mesh.SetDefaults(c.ClusterKey); err != nil {
			return err
		}
	}

	if c.Metrics == nil {
		c.Metrics = &MetricsConfig{}
	}
	if err := c.Metrics.SetDefaults(); err != nil {
		return err
	}

	if c.Admin != nil {
		if err := c.Admin.SetDefaults(); err != nil {
			return err
		}
	}

	c.ApplyMemoryPurgeKeyDefaults()

	if c.Projects != nil {
		for _, project := range c.Projects {
			if err := project.SetDefaults(opts); err != nil {
				return err
			}
		}
	}
	if len(c.Projects) == 0 {
		log.Warn().Msg("no projects found in config; will add a default 'main' project")
		c.Server.Aliasing = &AliasingConfig{
			// Since we're adding only 1 project let's add an aliasing rule so users can send requests to /evm/123 without specifying the project id (/main/evm/123)
			Rules: []*AliasingRuleConfig{
				{
					MatchDomain:  "*",
					ServeProject: "main",
				},
			},
		}
		c.Projects = []*ProjectConfig{
			{
				Id: "main",
				NetworkDefaults: &NetworkDefaults{
					Evm: &EvmNetworkConfig{
						Integrity: &EvmIntegrityConfig{
							EnforceHighestBlock:        util.BoolPtr(true),
							EnforceGetLogsBlockRange:   util.BoolPtr(true),
							EnforceNonNullTaggedBlocks: util.BoolPtr(true),
						},
						GetLogsMaxAllowedRange: 30_000,
						GetLogsSplitOnError:    util.BoolPtr(true),
					},
					Failsafe: []*FailsafeConfig{
						{
							MatchMethod: "*",
							Retry: &RetryPolicyConfig{
								MaxAttempts:     5,
								Delay:           Duration(0),
								Jitter:          Duration(0),
								BackoffMaxDelay: Duration(0),
								BackoffFactor:   1.0,
							},
							Timeout: &TimeoutPolicyConfig{
								Duration: NewStaticDuration(120 * time.Second),
							},
							Hedge: &HedgePolicyConfig{
								Delay:    &AdaptiveDuration{Quantile: 0.7},
								MaxCount: 2,
							},
						},
					},
				},
				UpstreamDefaults: &UpstreamConfig{
					Evm: &EvmUpstreamConfig{
						GetLogsAutoSplittingRangeThreshold: 5000,
					},
					Failsafe: []*FailsafeConfig{
						{
							MatchMethod: "*",
							Retry: &RetryPolicyConfig{
								MaxAttempts: 1,
								Delay:       Duration(500 * time.Millisecond),
							},
							Timeout: &TimeoutPolicyConfig{
								Duration: NewStaticDuration(60 * time.Second),
							},
						},
					},
				},
			},
		}
		err := c.Projects[0].SetDefaults(opts)
		if err != nil {
			return err
		}
	}

	if c.RateLimiters != nil {
		if err := c.RateLimiters.SetDefaults(); err != nil {
			return err
		}
	}

	if c.Shared != nil {
		if err := c.Shared.SetDefaults(); err != nil {
			return err
		}
	}

	return nil
}

func (s *SharedConfig) SetDefaults() error {
	if s == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(s.Auth)) {
		authCfg := s.Auth[name]
		if authCfg == nil {
			continue
		}
		if err := authCfg.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for shared.auth['%s']: %w", name, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.NetworkDefaults)) {
		ndCfg := s.NetworkDefaults[name]
		if ndCfg == nil {
			continue
		}
		if err := ndCfg.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for shared.networkDefaults['%s']: %w", name, err)
		}
	}
	return nil
}

var DefaultStatefulMethodNames = []string{
	"eth_newFilter",
	"eth_newBlockFilter",
	"eth_newPendingTransactionFilter",
	"eth_getFilterChanges",
	"eth_getFilterLogs",
	"eth_uninstallFilter",
}

// These methods return a fixed value that does not change over time
var DefaultStaticCacheMethods = map[string]*CacheMethodConfig{
	"eth_chainId": {
		Finalized: true,
	},
	"net_version": {
		Finalized: true,
	},
}

// These methods return a value that changes in realtime (e.g. per block)
var DefaultRealtimeCacheMethods = map[string]*CacheMethodConfig{
	"eth_hashrate": {
		Realtime: true,
	},
	"eth_mining": {
		Realtime: true,
	},
	"eth_syncing": {
		Realtime: true,
	},
	"net_peerCount": {
		Realtime: true,
	},
	"eth_gasPrice": {
		Realtime: true,
	},
	"eth_maxPriorityFeePerGas": {
		Realtime: true,
	},
	"eth_blobBaseFee": {
		Realtime: true,
	},
	"eth_blockNumber": {
		Realtime: true,
		RespRefs: [][]interface{}{
			{}, // Means response is a direct hex string for block number
		},
	},
	"erigon_blockNumber": {
		Realtime: true,
		RespRefs: [][]interface{}{
			{}, // Means response is a direct hex string for block number
		},
	},
}

// Common path references to where to find the block number, tag or hash in the request
var FirstParam = [][]interface{}{
	{0},
}
var SecondParam = [][]interface{}{
	{1},
}
var ThirdParam = [][]interface{}{
	{2},
}
var NumberOrHashParam = [][]interface{}{
	{"number"},
	{"hash"},
}
var BlockNumberOrBlockHashParam = [][]interface{}{
	{"blockNumber"},
	{"blockHash"},
}

// This special case of "*" is used for methods that can be cached regardless of their block number or hash
var ArbitraryBlock = [][]interface{}{
	{"*"},
}

// These methods always reference block number, tag or hash in their request (and sometimes in response)
var DefaultWithBlockCacheMethods = map[string]*CacheMethodConfig{
	"eth_getLogs": {
		ReqRefs: [][]interface{}{
			{0, "fromBlock"},
			{0, "toBlock"},
			{0, "blockHash"},
		},
		// evm/eth_getLogs.go hook already enforces lower/upper-bound against per-upstream latest/finality, so we don't need to enforce it here.
		EnforceBlockAvailability: util.BoolPtr(false),
	},
	"eth_getBlockByHash": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
	},
	"eth_getBlockByNumber": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
		// The network-level future-block refusal and enforceNonNullBlock cover
		// numeric blocks; per-upstream bounds are not gated for this method.
		// Numeric blocks beyond an upstream's known head will be forwarded and may return
		// missing-data, which the failsafe retry policy can space out via emptyResultDelay.
		EnforceBlockAvailability: util.BoolPtr(false),
	},
	"eth_getHeaderByHash": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
	},
	"eth_getHeaderByNumber": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
		// Same network-level future-block refusal and enforceNonNullBlock handling
		// as eth_getBlockByNumber.
		EnforceBlockAvailability: util.BoolPtr(false),
	},
	"eth_getTransactionByBlockHashAndIndex": {
		ReqRefs:  FirstParam,
		RespRefs: BlockNumberOrBlockHashParam,
	},
	"eth_getTransactionByBlockNumberAndIndex": {
		ReqRefs:  FirstParam,
		RespRefs: BlockNumberOrBlockHashParam,
	},
	"eth_getUncleByBlockHashAndIndex": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
	},
	"eth_getUncleByBlockNumberAndIndex": {
		ReqRefs:  FirstParam,
		RespRefs: NumberOrHashParam,
	},
	"eth_getBlockTransactionCountByHash": {
		ReqRefs: FirstParam,
	},
	"eth_getBlockTransactionCountByNumber": {
		ReqRefs: FirstParam,
	},
	"eth_getUncleCountByBlockHash": {
		ReqRefs: FirstParam,
	},
	"eth_getUncleCountByBlockNumber": {
		ReqRefs: FirstParam,
	},
	"eth_getStorageAt": {
		ReqRefs: ThirdParam,
	},
	"eth_getBalance": {
		ReqRefs: SecondParam,
	},
	"eth_getTransactionCount": {
		ReqRefs: SecondParam,
	},
	"eth_getCode": {
		ReqRefs: SecondParam,
	},
	"eth_call": {
		ReqRefs: SecondParam,
	},
	"eth_estimateGas": {
		ReqRefs: SecondParam,
	},
	"eth_createAccessList": {
		ReqRefs: SecondParam,
	},
	"eth_callMany": {
		// The state context object; its blockNumber leaf is the selector.
		ReqRefs: SecondParam,
	},
	"trace_call": {
		// Support both param orderings used in the wild:
		// - second param as block tag/number (e.g., ["latest"])
		// - third param as block tag/number when second param is trace types/config
		ReqRefs: [][]interface{}{
			{1}, // second param
			{2}, // third param
		},
	},
	"debug_traceCall": {
		ReqRefs: SecondParam,
	},
	"eth_getProof": {
		ReqRefs: ThirdParam,
	},
	// arbtrace_* keep their "latest": Arbitrum classic nodes serve them, and
	// their latest is not the network's (spec §7).
	"arbtrace_call": {
		ReqRefs:            ThirdParam,
		TranslateLatestTag: util.BoolPtr(false),
	},
	"eth_feeHistory": {
		ReqRefs: SecondParam,
	},
	"eth_getAccount": {
		ReqRefs: SecondParam,
	},
	"eth_simulateV1": {
		ReqRefs: SecondParam,
	},
	"erigon_getBlockByTimestamp": {
		ReqRefs: SecondParam,
	},
	"arbtrace_callMany": {
		ReqRefs:            SecondParam,
		TranslateLatestTag: util.BoolPtr(false),
	},
	"eth_getBlockReceipts": {
		ReqRefs: [][]interface{}{
			{0},
			{0, "blockHash"},
			{0, "blockNumber"},
		},
		RespRefs: [][]interface{}{
			{0, "blockHash"},
			{0, "blockNumber"},
		},
	},
	"trace_block": {
		ReqRefs: FirstParam,
	},
	"trace_filter": {
		ReqRefs: [][]interface{}{
			{0, "fromBlock"},
			{0, "toBlock"},
		},
		// architecture/evm/trace_filter.go hook enforces lower/upper-bound against per-upstream latest/finality.
		EnforceBlockAvailability: util.BoolPtr(false),
	},
	"arbtrace_filter": {
		ReqRefs: [][]interface{}{
			{0, "fromBlock"},
			{0, "toBlock"},
		},
		// architecture/evm/trace_filter.go hook enforces lower/upper-bound against per-upstream latest/finality.
		EnforceBlockAvailability: util.BoolPtr(false),
		TranslateLatestTag:       util.BoolPtr(false),
	},
	"debug_traceBlockByNumber": {
		ReqRefs: FirstParam,
	},
	"trace_replayBlockTransactions": {
		ReqRefs: FirstParam,
	},
	"debug_storageRangeAt": {
		ReqRefs: FirstParam,
	},
	"debug_traceBlockByHash": {
		ReqRefs: FirstParam,
	},
	"debug_getRawBlock": {
		ReqRefs: FirstParam,
	},
	"debug_getRawHeader": {
		ReqRefs: FirstParam,
	},
	"debug_getRawReceipts": {
		ReqRefs: FirstParam,
	},
	"erigon_getHeaderByNumber": {
		ReqRefs: FirstParam,
	},
	"arbtrace_block": {
		ReqRefs:            FirstParam,
		TranslateLatestTag: util.BoolPtr(false),
	},
	"arbtrace_replayBlockTransactions": {
		ReqRefs:            FirstParam,
		TranslateLatestTag: util.BoolPtr(false),
	},
}

// Special methods that can be cached regardless of block.
// Most often finality of these responses is 'unknown'.
// For these data it is safe to keep the data in cache even after reorg,
// because if client explcitly querying such data (e.g. a specific tx hash receipt)
// they know it might be reorged from a separate process.
// For example this is not safe to do for eth_getBlockByNumber because users
// require this method always give them current accurate data (even if it's reorged).
// Returning "*" as blockRef means that these data are safe be cached irrevelant of their block.
var DefaultSpecialCacheMethods = map[string]*CacheMethodConfig{
	"eth_getTransactionReceipt": {
		ReqRefs:  ArbitraryBlock,
		RespRefs: BlockNumberOrBlockHashParam,
	},
	"eth_getTransactionByHash": {
		ReqRefs:  ArbitraryBlock,
		RespRefs: BlockNumberOrBlockHashParam,
	},
	"arbtrace_replayTransaction": {
		ReqRefs:            ArbitraryBlock,
		TranslateLatestTag: util.BoolPtr(false),
	},
	"trace_replayTransaction": {
		ReqRefs: ArbitraryBlock,
	},
	"debug_traceTransaction": {
		ReqRefs: ArbitraryBlock,
	},
	"trace_rawTransaction": {
		ReqRefs: ArbitraryBlock,
	},
	"trace_transaction": {
		ReqRefs: ArbitraryBlock,
	},
	"debug_traceBlock": {
		ReqRefs: ArbitraryBlock,
	},
}

// FindCacheMethodConfig resolves a method name against a method-config map
// (the default tables above, or an operator's methods.definitions). An exact
// key match wins; otherwise the match is case-insensitive. Hook dispatch
// (architecture/evm/hooks.go) routes methods case-insensitively, so per-method
// config MUST resolve the same way — otherwise a non-canonical casing like
// "ETH_CALL" dispatches into method-specific logic (e.g. the state-boundary
// gate) but resolves no config, silently disabling gating, caching, and
// block-ref extraction for that request.
//
// Canonicalization is lookup-only: per JSON-RPC 2.0 the method member is
// case-sensitive, so the wire string is forwarded to upstreams verbatim and
// the upstream stays the authority on whether a given casing exists.
//
// Nil-valued entries are treated as absent (callers fall through to defaults,
// as they do today). If a map pathologically holds two casings of the same
// name, exact match wins and otherwise the lexicographically smallest key is
// picked, so resolution never depends on map iteration order.
func FindCacheMethodConfig(defs map[string]*CacheMethodConfig, method string) *CacheMethodConfig {
	if len(defs) == 0 {
		return nil
	}
	if cfg, ok := defs[method]; ok && cfg != nil {
		return cfg
	}
	var bestKey string
	var best *CacheMethodConfig
	for k, v := range defs {
		if v == nil || !strings.EqualFold(k, method) {
			continue
		}
		if best == nil || k < bestKey {
			bestKey, best = k, v
		}
	}
	return best
}

// findCacheMethodKey resolves the KEY that FindCacheMethodConfig would match,
// with the same exact-then-fold precedence. Unlike FindCacheMethodConfig it also
// reports keys whose value is nil, so config-load code can normalize the entry
// in place instead of adding a second key that differs only in letter case.
func findCacheMethodKey(defs map[string]*CacheMethodConfig, method string) (string, bool) {
	if _, ok := defs[method]; ok {
		return method, true
	}
	var bestKey string
	var found bool
	for k := range defs {
		if !strings.EqualFold(k, method) {
			continue
		}
		if !found || k < bestKey {
			bestKey, found = k, true
		}
	}
	return bestKey, found
}

// lowerCacheMethodIndex builds a lowercase-keyed view of a method-config map so
// a non-canonical casing resolves with one map lookup instead of a scan of every
// entry on the request path. Duplicate casings collapse the same way
// FindCacheMethodConfig resolves them (smallest key wins), and nil-valued
// entries are omitted, so the index and the scan always agree.
//
// The index is a snapshot: build it only for maps that are immutable afterwards
// (the built-in tables, and Definitions once SetDefaults has run).
func lowerCacheMethodIndex(defs map[string]*CacheMethodConfig) map[string]*CacheMethodConfig {
	if len(defs) == 0 {
		return nil
	}
	idx := make(map[string]*CacheMethodConfig, len(defs))
	src := make(map[string]string, len(defs))
	for k, v := range defs {
		if v == nil {
			continue
		}
		lk := strings.ToLower(k)
		if prev, ok := src[lk]; ok && prev < k {
			continue
		}
		src[lk], idx[lk] = k, v
	}
	return idx
}

// defaultCacheMethodLookupOrder is the precedence used when resolving a method
// against the built-in tables (with-block first, static last).
var defaultCacheMethodLookupOrder = []map[string]*CacheMethodConfig{
	DefaultWithBlockCacheMethods,
	DefaultSpecialCacheMethods,
	DefaultRealtimeCacheMethods,
	DefaultStaticCacheMethods,
}

// The tables are flattened once into a by-name and a by-lowercase map, in
// precedence order (first table to define a name wins), so resolving a method —
// including the unknown-method case that hits neither — costs at most two map
// lookups instead of walking four tables.
var (
	defaultCacheMethodsByName = func() map[string]*CacheMethodConfig {
		flat := map[string]*CacheMethodConfig{}
		for _, table := range defaultCacheMethodLookupOrder {
			for name, cfg := range table {
				if cfg == nil {
					continue
				}
				if _, taken := flat[name]; !taken {
					flat[name] = cfg
				}
			}
		}
		return flat
	}()
	defaultCacheMethodsByLower = lowerCacheMethodIndex(defaultCacheMethodsByName)
	defaultWithBlockLowerIndex = lowerCacheMethodIndex(DefaultWithBlockCacheMethods)
)

// FindDefaultCacheMethodConfig resolves a method against the built-in tables in
// their usual precedence order, case-insensitively (see FindCacheMethodConfig
// for why the lookup must be case-insensitive).
func FindDefaultCacheMethodConfig(method string) *CacheMethodConfig {
	if cfg, ok := defaultCacheMethodsByName[method]; ok {
		return cfg
	}
	// Only non-canonical casings pay for the fold; strings.ToLower does not
	// allocate for an already-lowercase name.
	return defaultCacheMethodsByLower[strings.ToLower(method)]
}

// ResolveMethodConfig resolves a method against the network's
// methods.definitions, then the built-in tables. Networks configured with
// preserveDefaultMethods:false keep only their own definitions, so the
// built-in fallback is what still resolves the standard methods.
func ResolveMethodConfig(method string, network Network) *CacheMethodConfig {
	if network != nil {
		if cfg := network.Config(); cfg != nil {
			if mc := cfg.Methods.FindMethodConfig(method); mc != nil {
				return mc
			}
		}
	}
	return FindDefaultCacheMethodConfig(method)
}

// IsKnownMethodName reports whether method is, exactly, a name m defines or a
// built-in table does: a set config bounds, so a cache keyed by it cannot be
// grown by client input (casing variants included).
func IsKnownMethodName(m *MethodsConfig, method string) bool {
	if m != nil && m.Definitions[method] != nil {
		return true
	}
	return defaultCacheMethodsByName[method] != nil
}

// DefaultWithBlockMethodConfig resolves a method against DefaultWithBlockCacheMethods
// only — the table that carries the system defaults for block-availability
// enforcement.
func DefaultWithBlockMethodConfig(method string) *CacheMethodConfig {
	if cfg, ok := DefaultWithBlockCacheMethods[method]; ok && cfg != nil {
		return cfg
	}
	return defaultWithBlockLowerIndex[strings.ToLower(method)]
}

// FindMethodConfig resolves a method against the operator's methods.definitions,
// case-insensitively. Prefer it over indexing Definitions directly: an exact-case
// index silently misses non-canonical casings, which is how gating and caching
// came to be skipped for requests like "ETH_CALL".
//
// Definitions must not be mutated after SetDefaults — the lowercase index built
// there is a snapshot. Configs built programmatically (tests) have no index and
// fall back to a scan, so resolution never depends on the index existing.
func (m *MethodsConfig) FindMethodConfig(method string) *CacheMethodConfig {
	if m == nil || len(m.Definitions) == 0 {
		return nil
	}
	if cfg, ok := m.Definitions[method]; ok && cfg != nil {
		return cfg
	}
	if m.lowerIndex != nil {
		return m.lowerIndex[strings.ToLower(method)]
	}
	return FindCacheMethodConfig(m.Definitions, method)
}

// applyMethodOverrides copies operator definitions over the merged defaults. An
// override REPLACES the entry it shadows even when the two keys differ only in
// letter case: leaving both would make one logical method resolve to different
// config depending on the casing the client happens to send. Keys are applied in
// sorted order so the outcome never depends on map iteration order.
func applyMethodOverrides(merged, overrides map[string]*CacheMethodConfig) {
	if len(overrides) == 0 {
		return
	}
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if shadowed, ok := findCacheMethodKey(merged, name); ok && shadowed != name {
			log.Warn().
				Str("method", name).
				Str("replaces", shadowed).
				Msg("methods.definitions entry replaces an entry that differs only in letter case")
			delete(merged, shadowed)
		}
		merged[name] = overrides[name]
	}
}

// markStatefulMethod enforces the stateful flag on whichever entry resolves the
// method, keeping the operator's own key so no second, differently-cased entry
// appears. A nil-valued entry (YAML `eth_newFilter: ~`) is replaced rather than
// dereferenced — nil means "no cache config", not "not stateful".
func markStatefulMethod(defs map[string]*CacheMethodConfig, method string) {
	key, ok := findCacheMethodKey(defs, method)
	if !ok {
		defs[method] = &CacheMethodConfig{Stateful: true}
		return
	}
	if cfg := defs[key]; cfg != nil {
		cfg.Stateful = true
		return
	}
	defs[key] = &CacheMethodConfig{Stateful: true}
}

// ConsensusDefaultEvalTimeout is the wall-clock cap applied when
// customPolicy.evalTimeout is omitted (0). Kept in sync with
// ConsensusPolicyConfig.SetDefaults so NewConsensus (used by tests and any
// caller that skips SetDefaults) cannot disable the selector timeout by
// accident. Lives in defaults.go (tygo-excluded) so it is not emitted as
// invalid TypeScript (`N * time.Millisecond` → `N * any`).
const ConsensusDefaultEvalTimeout = 50 * time.Millisecond

func (c *CacheConfig) SetDefaults() error {
	if c.CachingStrategy == "" {
		c.CachingStrategy = CachingStrategyDefaultAllow
	}
	if len(c.Policies) > 0 {
		for _, policy := range c.Policies {
			if err := policy.SetDefaults(); err != nil {
				return fmt.Errorf("failed to set defaults for cache policy: %w", err)
			}
		}
	}
	if len(c.Connectors) > 0 {
		for _, connector := range c.Connectors {
			if err := connector.SetDefaults(connectorScopeCache); err != nil {
				return fmt.Errorf("failed to set defaults for cache connector: %w", err)
			}
		}
	}

	// Set compression defaults
	if c.Compression == nil {
		c.Compression = &CompressionConfig{}
	}
	if err := c.Compression.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for compression: %w", err)
	}

	return nil
}

func (m *MethodsConfig) SetDefaults() error {
	defs := m.Definitions

	// Defaults apply unless the user supplied definitions and opted out of them.
	if len(defs) == 0 || m.PreserveDefaultMethods {
		mergedMethods := map[string]*CacheMethodConfig{}
		for name, method := range DefaultStaticCacheMethods {
			mergedMethods[name] = method
		}
		for name, method := range DefaultRealtimeCacheMethods {
			mergedMethods[name] = method
		}
		for name, method := range DefaultWithBlockCacheMethods {
			mergedMethods[name] = method
		}
		for name, method := range DefaultSpecialCacheMethods {
			mergedMethods[name] = method
		}
		applyMethodOverrides(mergedMethods, defs)
		defs = mergedMethods
	}

	// Stateful markers are enforced LAST, so refining a stateful method's caching
	// never silently drops the single-upstream guard, whatever key casing the
	// operator used.
	for _, mn := range DefaultStatefulMethodNames {
		markStatefulMethod(defs, mn)
	}

	m.Definitions = defs
	m.lowerIndex = lowerCacheMethodIndex(defs)

	return nil
}

func (c *CompressionConfig) SetDefaults() error {
	// Enable compression by default
	if c.Enabled == nil {
		c.Enabled = util.BoolPtr(true)
	}

	// Default to zstd algorithm
	if c.Algorithm == "" {
		c.Algorithm = "zstd"
	}

	// Default to fastest compression for optimal performance
	if c.ZstdLevel == "" {
		c.ZstdLevel = "fastest"
	}

	// Default threshold of 1KB based on real-world experience
	// JSON-RPC responses smaller than 1KB typically don't benefit much from compression
	// due to the overhead, while larger responses (blocks, logs, traces) see significant savings
	if c.Threshold == 0 {
		c.Threshold = 1024
	}

	return nil
}

func (c *CachePolicyConfig) SetDefaults() error {
	if c.Method == "" {
		c.Method = "*"
	}
	if c.Network == "" {
		c.Network = "*"
	}
	if c.AppliesTo == "" {
		c.AppliesTo = CachePolicyAppliesToBoth
	}

	return nil
}

func (c *TracingConfig) SetDefaults() error {
	if c.Protocol == "" {
		c.Protocol = "grpc"
	}
	if c.Endpoint == "" {
		if c.Protocol == TracingProtocolGrpc {
			c.Endpoint = "localhost:4317"
		} else {
			c.Endpoint = "http://localhost:4318"
		}
	}
	if c.SampleRate == 0 {
		c.SampleRate = 1.0
	}
	if c.ServiceName == "" {
		c.ServiceName = "erpc"
	}

	return nil
}

func (s *ServerConfig) SetDefaults() error {
	if s.ListenV4 == nil {
		if !util.IsTest() || os.Getenv("FORCE_TEST_LISTEN_V4") == "true" {
			s.ListenV4 = util.BoolPtr(true)
		}
	}
	if s.HttpHostV4 == nil {
		s.HttpHostV4 = util.StringPtr("0.0.0.0")
	}
	if s.HttpHostV6 == nil {
		s.HttpHostV6 = util.StringPtr("[::]")
	}
	// Handle deprecated HttpPort -> HttpPortV4 migration
	if s.HttpPort != nil && s.HttpPortV4 == nil {
		s.HttpPortV4 = s.HttpPort // Migrate deprecated field
	}
	if s.HttpPortV4 == nil {
		s.HttpPortV4 = util.IntPtr(4000)
	}
	// Keep HttpPort for backward compatibility (will be same as HttpPortV4)
	if s.HttpPort == nil {
		s.HttpPort = s.HttpPortV4
	}
	// Handle deprecated HttpPort -> HttpPortV6 migration for backward compatibility
	if s.HttpPort != nil && s.HttpPortV6 == nil {
		s.HttpPortV6 = util.IntPtr(*s.HttpPort + 1000)
	}
	if s.HttpPortV6 == nil {
		s.HttpPortV6 = util.IntPtr(5000) // Default: avoid 4001 (metrics)
	}
	if s.GrpcEnabled == nil {
		s.GrpcEnabled = util.BoolPtr(false)
	}
	if s.GrpcHostV4 == nil && s.HttpHostV4 != nil {
		v := *s.HttpHostV4
		s.GrpcHostV4 = &v
	}
	if s.GrpcPortV4 == nil && s.HttpPortV4 != nil {
		v := *s.HttpPortV4
		s.GrpcPortV4 = &v
	}
	if s.GrpcHostV6 == nil && s.HttpHostV6 != nil {
		v := *s.HttpHostV6
		s.GrpcHostV6 = &v
	}
	if s.GrpcPortV6 == nil && s.HttpPortV6 != nil {
		v := *s.HttpPortV6
		s.GrpcPortV6 = &v
	}
	if s.GrpcMaxRecvMsgSize == nil {
		s.GrpcMaxRecvMsgSize = util.IntPtr(100 * 1024 * 1024)
	}
	if s.GrpcMaxSendMsgSize == nil {
		s.GrpcMaxSendMsgSize = util.IntPtr(100 * 1024 * 1024)
	}
	if s.GrpcReflection == nil {
		s.GrpcReflection = util.BoolPtr(true)
	}
	if s.MaxTimeout == nil {
		d := Duration(150 * time.Second)
		s.MaxTimeout = &d
	}
	if s.ReadTimeout == nil {
		d := Duration(30 * time.Second)
		s.ReadTimeout = &d
	}
	if s.WriteTimeout == nil {
		d := Duration(120 * time.Second)
		s.WriteTimeout = &d
	}
	if s.EnableGzip == nil {
		s.EnableGzip = util.BoolPtr(true)
	}
	if s.WaitBeforeShutdown == nil {
		d := Duration(10 * time.Second)
		s.WaitBeforeShutdown = &d
	}
	if s.WaitAfterShutdown == nil {
		d := Duration(10 * time.Second)
		s.WaitAfterShutdown = &d
	}
	if s.IncludeErrorDetails == nil {
		s.IncludeErrorDetails = util.BoolPtr(true)
	}
	if s.ExecutionHeaders == nil {
		m := ExecutionHeadersAll
		s.ExecutionHeaders = &m
	}
	if s.CostHeaders == nil {
		s.CostHeaders = util.BoolPtr(false)
	}

	if s.WebSocket == nil {
		s.WebSocket = &WebSocketServerConfig{}
	}
	if s.WebSocket.Enabled == nil {
		s.WebSocket.Enabled = util.BoolPtr(false)
	}
	if s.WebSocket.ReadBufferSize == 0 {
		s.WebSocket.ReadBufferSize = 4096
	}
	if s.WebSocket.WriteBufferSize == 0 {
		s.WebSocket.WriteBufferSize = 4096
	}
	if s.WebSocket.MaxMessageSize == 0 {
		s.WebSocket.MaxMessageSize = 1 * 1024 * 1024 // 1MB
	}
	if s.WebSocket.PingInterval == nil {
		d := Duration(30 * time.Second)
		s.WebSocket.PingInterval = &d
	}
	if s.WebSocket.MaxSubscriptionsPerConnection == 0 {
		s.WebSocket.MaxSubscriptionsPerConnection = 100
	}
	if s.WebSocket.MaxConcurrentRequestsPerConnection == 0 {
		// Same as the HTTP/2 per-connection stream limit on this listener.
		s.WebSocket.MaxConcurrentRequestsPerConnection = 250
	}
	// Safe defaults for client IP resolution
	if len(s.TrustedIPForwarders) == 0 {
		// Only loopback by default; do not trust private subnets unless explicitly configured
		s.TrustedIPForwarders = []string{"127.0.0.1/8", "::1/128"}
	}
	if s.TrustedIPHeaders == nil {
		// Empty by default to avoid trusting headers unless explicitly configured
		s.TrustedIPHeaders = []string{}
	}

	return nil
}

func (h *HealthCheckConfig) SetDefaults() error {
	if h.Mode == "" {
		h.Mode = HealthCheckModeNetworks
	}
	if h.DefaultEval == "" {
		h.DefaultEval = EvalAnyInitializedUpstreams
	}

	return nil
}

func (m *MetricsConfig) SetDefaults() error {
	if m.Enabled == nil && !util.IsTest() {
		m.Enabled = util.BoolPtr(true)
	}
	// Mirrors ServerConfig: IPv4 on by default, IPv6 opt-in. If the caller
	// explicitly turns on IPv6 without setting listenV4, leave listenV4 nil so
	// an IPv6-only config does not silently expose 0.0.0.0 on IPv4. Unlike the
	// server there is no test gate here, because Enabled already stays nil
	// under go test, so nothing binds unless a test asks for it.
	if m.ListenV4 == nil && (m.ListenV6 == nil || !*m.ListenV6) {
		m.ListenV4 = util.BoolPtr(true)
	}
	if m.HostV4 == nil {
		m.HostV4 = util.StringPtr("0.0.0.0")
	}
	if m.HostV6 == nil {
		m.HostV6 = util.StringPtr("[::]")
	}
	if m.Port == nil {
		m.Port = util.IntPtr(4001)
	}
	if m.ErrorLabelMode == "" {
		m.ErrorLabelMode = ErrorLabelModeCompact
	}
	if m.CounterIdleEvictionAfter == nil {
		// Mirrors telemetry.DefaultCounterIdleEvictionAfter — conservative
		// 24h so only clearly-dead label combinations are released.
		m.CounterIdleEvictionAfter = Duration(24 * time.Hour).Ptr()
	}

	return nil
}

func (a *AdminConfig) SetDefaults() error {
	if a.Auth != nil {
		if err := a.Auth.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for auth: %w", err)
		}
	}
	if a.CORS == nil {
		// It is safe to enable CORS of * for admin endpoint since requests are protected by Secret Tokens
		a.CORS = &CORSConfig{
			AllowedOrigins:   []string{"*"},
			AllowCredentials: util.BoolPtr(false),
		}
	}
	if err := a.CORS.SetDefaults(); err != nil {
		return err
	}

	return nil
}

func (c *SharedStateConfig) SetDefaults(defClusterKey string) error {
	if c.Connector == nil {
		c.Connector = &ConnectorConfig{
			Id:     "memory",
			Driver: DriverMemory,
			Memory: &MemoryConnectorConfig{
				MaxItems: 100_000, MaxTotalSize: "1GB",
			},
		}
	} else {
		if c.Connector.Id == "" {
			c.Connector.Id = string(c.Connector.Driver)
		}
	}
	if c.ClusterKey == "" {
		c.ClusterKey = defClusterKey
	}
	if c.FallbackTimeout == 0 {
		// Default timeout for Redis operations (lock/get/set/publish)
		// Allow sufficient time for network latency to cloud Redis while still failing fast
		c.FallbackTimeout = Duration(3 * time.Second)
	}
	// Each remote call of a counter waits up to fallbackTimeout. The drivers' own
	// get/set defaults (1s get) cut a slow backend's reconcile read short, and the
	// push then wrote blind, so unset ones take fallbackTimeout here.
	conn := c.Connector
	switch conn.Driver {
	case DriverRedis:
		if conn.Redis == nil {
			conn.Redis = &RedisConnectorConfig{}
		}
	case DriverPostgreSQL:
		if conn.PostgreSQL == nil {
			conn.PostgreSQL = &PostgreSQLConnectorConfig{}
		}
	case DriverDynamoDB:
		if conn.DynamoDB == nil {
			conn.DynamoDB = &DynamoDBConnectorConfig{}
		}
	}
	var timeouts []*Duration
	if r := conn.Redis; r != nil {
		timeouts = append(timeouts, &r.GetTimeout, &r.SetTimeout)
	}
	if p := conn.PostgreSQL; p != nil {
		timeouts = append(timeouts, &p.GetTimeout, &p.SetTimeout)
	}
	if d := conn.DynamoDB; d != nil {
		timeouts = append(timeouts, &d.GetTimeout, &d.SetTimeout)
	}
	for _, t := range timeouts {
		if *t == 0 {
			*t = c.FallbackTimeout
		}
	}
	if err := conn.SetDefaults(connectorScopeSharedState); err != nil {
		return err
	}
	if c.LockTtl == 0 {
		// The lock covers the reconcile read and write, each up to fallbackTimeout,
		// plus a 1s margin
		c.LockTtl = 2*c.FallbackTimeout + Duration(time.Second)
	}
	if c.LockMaxWait == 0 {
		// Below the default lockRetryInterval (500ms): a held lock gets one try
		c.LockMaxWait = Duration(100 * time.Millisecond)
	}
	if c.UpdateMaxWait == 0 {
		// How long the foreground waits for the update function before returning stale
		c.UpdateMaxWait = Duration(50 * time.Millisecond)
	}
	if c.HeadMesh != nil {
		c.HeadMesh.SetDefaults(c.ClusterKey)
	}
	return nil
}

func (h *HeadMeshConfig) SetDefaults(defKeyPrefix string) {
	if h == nil {
		return
	}
	if h.KeyPrefix == "" {
		h.KeyPrefix = defKeyPrefix
	}
	if h.LeaseTtl == 0 {
		h.LeaseTtl = Duration(15 * time.Second)
	}
	if h.FallbackAfter == 0 {
		h.FallbackAfter = Duration(2 * time.Second)
	}
}

func (d *DatabaseConfig) SetDefaults(defClusterKey string) error {
	if d.EvmJsonRpcCache != nil {
		if err := d.EvmJsonRpcCache.SetDefaults(); err != nil {
			return err
		}
	}
	if d.SvmJsonRpcCache != nil {
		if err := d.SvmJsonRpcCache.SetDefaults(); err != nil {
			return err
		}
	}
	if d.SharedState != nil {
		if err := d.SharedState.SetDefaults(defClusterKey); err != nil {
			return err
		}
	}

	return nil
}

func (c *ConnectorConfig) SetDefaults(scope connectorScope) error {
	if c.Id == "" {
		c.Id = string(scope) + "-" + string(c.Driver)
	}
	if c.FailsafeForGets != nil {
		for idx, f := range c.FailsafeForGets {
			if f == nil {
				continue
			}
			if f.MatchMethod == "" {
				f.MatchMethod = "*"
			}
			if err := f.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for policy #%d in failsafeForGets: %w", idx, err)
			}
		}
	}
	if c.FailsafeForSets != nil {
		for idx, f := range c.FailsafeForSets {
			if f == nil {
				continue
			}
			if f.MatchMethod == "" {
				f.MatchMethod = "*"
			}
			if err := f.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for policy #%d in failsafeForSets: %w", idx, err)
			}
		}
	}
	if c.Memory != nil {
		c.Driver = DriverMemory
	}
	if c.Driver == DriverMemory {
		if c.Memory == nil {
			c.Memory = &MemoryConnectorConfig{}
		}
		if err := c.Memory.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for memory connector: %w", err)
		}
	}
	if c.Redis != nil {
		c.Driver = DriverRedis
	}
	if c.Driver == DriverRedis {
		if c.Redis == nil {
			c.Redis = &RedisConnectorConfig{}
		}
		if err := c.Redis.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for redis connector: %w", err)
		}
	}
	if c.PostgreSQL != nil {
		c.Driver = DriverPostgreSQL
	}
	if c.Driver == DriverPostgreSQL {
		if c.PostgreSQL == nil {
			c.PostgreSQL = &PostgreSQLConnectorConfig{}
		}
		if err := c.PostgreSQL.SetDefaults(scope); err != nil {
			return fmt.Errorf("failed to set defaults for postgres connector: %w", err)
		}
	}
	if c.DynamoDB != nil {
		c.Driver = DriverDynamoDB
	}
	if c.Driver == DriverDynamoDB {
		if c.DynamoDB == nil {
			c.DynamoDB = &DynamoDBConnectorConfig{}
		}
		if err := c.DynamoDB.SetDefaults(scope); err != nil {
			return fmt.Errorf("failed to set defaults for dynamo db connector: %w", err)
		}
	}
	if c.Grpc != nil {
		c.Driver = DriverGrpc
	}
	if c.Driver == DriverGrpc {
		if c.Grpc == nil {
			c.Grpc = &GrpcConnectorConfig{}
		}
		if c.Grpc.GetTimeout == 0 {
			c.Grpc.GetTimeout = Duration(100 * time.Millisecond)
		}
	}

	return nil
}

func (m *MemoryConnectorConfig) SetDefaults() error {
	if m.MaxItems == 0 {
		m.MaxItems = 100000
	}
	if m.MaxTotalSize == "" {
		m.MaxTotalSize = "1GB"
	}

	return nil
}

// ApplyMemoryPurgeKeyDefaults enables key retention on JSON-RPC cache memory
// connectors only when the admin endpoint allows erpc_purgeCache.
func (c *Config) ApplyMemoryPurgeKeyDefaults() {
	if c == nil || c.Database == nil || !c.Admin.AllowsMethod("erpc_purgeCache") {
		return
	}
	for _, cacheCfg := range []*CacheConfig{c.Database.EvmJsonRpcCache, c.Database.SvmJsonRpcCache} {
		if cacheCfg == nil {
			continue
		}
		for _, conn := range cacheCfg.Connectors {
			if conn != nil && conn.Memory != nil && (conn.Driver == "" || conn.Driver == DriverMemory) {
				conn.Memory.RetainKeysForPurge = true
			}
		}
	}
}

func (r *RedisConnectorConfig) SetDefaults() error {
	if r.URI != "" && r.Addr != "" {
		return fmt.Errorf(
			"redis connector: provide either 'uri' or 'addr/username/password/db', not both",
		)
	}

	// Set default values for timeouts and connection pool size
	// This must happen BEFORE the URI check to ensure timeouts are always set
	if r.ConnPoolSize == 0 {
		r.ConnPoolSize = 8
	}
	if r.InitTimeout == 0 {
		r.InitTimeout = Duration(5 * time.Second)
	}
	if r.GetTimeout == 0 {
		r.GetTimeout = Duration(1 * time.Second)
	}
	if r.SetTimeout == 0 {
		r.SetTimeout = Duration(3 * time.Second)
	}
	if r.LockRetryInterval == 0 {
		r.LockRetryInterval = Duration(500 * time.Millisecond)
	}

	if r.IAMAuth != nil && r.IAMAuth.Enabled {
		// AWS lowercases cache names at creation time; the SigV4-signed host
		// header must match exactly or authentication fails.
		r.IAMAuth.CacheName = strings.ToLower(strings.TrimSpace(r.IAMAuth.CacheName))

		// IAM auth requires TLS in-transit. Enable it so URI construction below
		// emits a rediss:// scheme.
		if r.TLS == nil {
			r.TLS = &TLSConfig{}
		}
		r.TLS.Enabled = true
	}

	// URI is provided directly
	if r.URI != "" {
		return nil
	}

	// URI needs to be constructed from individual fields

	// Clean up Addr if it has scheme prefixes
	r.Addr = strings.TrimPrefix(r.Addr, "rediss://")
	r.Addr = strings.TrimPrefix(r.Addr, "redis://")

	// Construct URI from discrete fields using net/url to ensure
	// credentials and host parts are safely escaped.
	if r.Addr != "" {
		// Split host and port; if port is missing default to 6379.
		host, port, err := net.SplitHostPort(r.Addr)
		if err != nil {
			host = r.Addr
			port = "6379"
		}

		scheme := "redis"
		if r.TLS != nil && r.TLS.Enabled {
			scheme = "rediss"
		}

		u := &url.URL{
			Scheme: scheme,
			Host:   net.JoinHostPort(host, port),
		}

		// Add credentials, automatically URL‑encoded by url.URL.
		if r.Username != "" || r.Password != "" {
			u.User = url.UserPassword(r.Username, r.Password)
		}

		// Always include the database index (mirrors previous behaviour).
		u.Path = "/" + strconv.Itoa(r.DB)

		r.URI = u.String()

		r.Addr = ""
		r.Username = ""
		r.Password = ""
		r.DB = 0
	}

	return nil
}

func (p *PostgreSQLConnectorConfig) SetDefaults(scope connectorScope) error {
	if p.Table == "" {
		switch scope {
		case connectorScopeSharedState:
			p.Table = "erpc_shared_state"
		case connectorScopeCache:
			p.Table = "erpc_json_rpc_cache"
		case connectorScopeAuth:
			p.Table = "erpc_auth"
		default:
			return fmt.Errorf("invalid connector scope: %s", scope)
		}
	}
	if p.MinConns == 0 {
		if scope == connectorScopeAuth {
			p.MinConns = 1
		} else {
			p.MinConns = 4
		}
	}
	if p.MaxConns == 0 {
		if scope == connectorScopeAuth {
			p.MaxConns = 4
		} else {
			p.MaxConns = 32
		}
	}
	if p.InitTimeout == 0 {
		p.InitTimeout = Duration(5 * time.Second)
	}
	if p.GetTimeout == 0 {
		p.GetTimeout = Duration(1 * time.Second)
	}
	if p.SetTimeout == 0 {
		p.SetTimeout = Duration(2 * time.Second)
	}

	if p.IAMAuth != nil && p.IAMAuth.Enabled {
		// Derive Endpoint and DBUser from ConnectionUri so operators don't need
		// to repeat themselves. Explicit values in IAMAuth still take precedence.
		if parsed, err := url.Parse(p.ConnectionUri); err == nil {
			if p.IAMAuth.Endpoint == "" {
				p.IAMAuth.Endpoint = parsed.Host // already host:port
			}
			if p.IAMAuth.DBUser == "" && parsed.User != nil {
				p.IAMAuth.DBUser = parsed.User.Username()
			}
		}

		// RDS IAM auth requires SSL — append sslmode=require if no sslmode is set yet.
		if parsed, err := url.Parse(p.ConnectionUri); err == nil && !parsed.Query().Has("sslmode") {
			sep := "?"
			if strings.Contains(p.ConnectionUri, "?") {
				sep = "&"
			}
			p.ConnectionUri += sep + "sslmode=require"
		}
	}

	return nil
}

func (d *DynamoDBConnectorConfig) SetDefaults(scope connectorScope) error {
	if d.Table == "" {
		switch scope {
		case connectorScopeSharedState:
			d.Table = "erpc_shared_state"
		case connectorScopeCache:
			d.Table = "erpc_json_rpc_cache"
		case connectorScopeAuth:
			d.Table = "erpc_auth"
		default:
			return fmt.Errorf("invalid connector scope: %s", scope)
		}
	}
	if d.PartitionKeyName == "" {
		d.PartitionKeyName = "groupKey"
	}
	if d.RangeKeyName == "" {
		d.RangeKeyName = "requestKey"
	}
	if d.ReverseIndexName == "" {
		d.ReverseIndexName = "idx_requestKey_groupKey"
	}
	if d.TTLAttributeName == "" {
		d.TTLAttributeName = "ttl"
	}
	if d.InitTimeout == 0 {
		d.InitTimeout = Duration(5 * time.Second)
	}
	if d.GetTimeout == 0 {
		d.GetTimeout = Duration(1 * time.Second)
	}
	if d.SetTimeout == 0 {
		d.SetTimeout = Duration(2 * time.Second)
	}
	if d.StatePollInterval == 0 {
		d.StatePollInterval = Duration(5 * time.Second)
	}

	return nil
}

func (p *ProjectConfig) SetDefaults(opts *DefaultOptions) error {
	if p.NetworkDefaults != nil {
		if err := p.NetworkDefaults.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for network defaults: %w", err)
		}
	}
	if p.UpstreamDefaults != nil {
		if err := p.UpstreamDefaults.SetDefaults(nil); err != nil {
			return fmt.Errorf("failed to set defaults for upstream defaults: %w", err)
		}
	}
	if len(p.Providers) == 0 && len(p.Upstreams) == 0 {
		if opts != nil && len(opts.Endpoints) > 0 {
			for _, endpoint := range opts.Endpoints {
				upstream := &UpstreamConfig{
					Endpoint: endpoint,
				}
				if err := upstream.SetDefaults(p.UpstreamDefaults); err != nil {
					return fmt.Errorf("failed to set defaults for upstream: %w", err)
				}
				p.Upstreams = append(p.Upstreams, upstream)
			}
		} else {
			log.Warn().Msg("no providers or upstreams found in project; will use default 'public' endpoints repository")
			repositoryCfg := &ProviderConfig{
				Id:     "public",
				Vendor: "repository",
				// Let the vendor use the default repository URL
			}
			if err := repositoryCfg.SetDefaults(p.UpstreamDefaults); err != nil {
				return fmt.Errorf("failed to set defaults for repository provider: %w", err)
			}
			p.Providers = append(p.Providers, repositoryCfg)
		}
	}
	if p.Providers == nil {
		p.Providers = []*ProviderConfig{}
	}
	for _, provider := range p.Providers {
		if err := provider.SetDefaults(p.UpstreamDefaults); err != nil {
			return fmt.Errorf("failed to set defaults for provider: %w", err)
		}
	}
	if p.Upstreams != nil {
		for i := 0; i < len(p.Upstreams); i++ {
			upstream := p.Upstreams[i]
			if p.UpstreamDefaults != nil {
				err := upstream.ApplyDefaults(p.UpstreamDefaults)
				if err != nil {
					return fmt.Errorf("failed to apply defaults for upstream: %w", err)
				}
			}
			if err := upstream.SetDefaults(p.UpstreamDefaults); err != nil {
				return fmt.Errorf("failed to set defaults for upstream: %w", err)
			}
			if provider, err := convertUpstreamToProvider(upstream); err != nil {
				return fmt.Errorf("failed to convert upstream (id: %s) to provider: %w", upstream.Id, err)
			} else if provider != nil {
				p.Providers = append(p.Providers, provider)
				p.Upstreams = slices.Delete(p.Upstreams, i, i+1)
				i--
			}
		}
	}
	for _, network := range p.Networks {
		if err := p.SetNetworkDefaults(network); err != nil {
			return err
		}
	}
	if p.Auth != nil {
		if err := p.Auth.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for auth: %w", err)
		}
	}
	if p.CORS != nil {
		if err := p.CORS.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for cors: %w", err)
		}
	}
	return nil
}

// SetNetworkDefaults resolves n against this project: its defaults, then the
// project-wide integrity block folded under n's own (network wins). It runs
// before any network is built from n, for configured and lazy networks alike:
// a network's trackers read n from their first message on.
func (p *ProjectConfig) SetNetworkDefaults(n *NetworkConfig) error {
	if err := n.SetDefaults(p.Upstreams, p.NetworkDefaults); err != nil {
		return fmt.Errorf("failed to set defaults for network: %w", err)
	}
	if p.Integrity != nil {
		n.Integrity = MergeIntegrityConfig(p.Integrity, n.Integrity)
	}
	return nil
}

func convertUpstreamToProvider(upstream *UpstreamConfig) (*ProviderConfig, error) {
	if strings.HasPrefix(upstream.Endpoint, "http://") ||
		strings.HasPrefix(upstream.Endpoint, "https://") ||
		strings.HasPrefix(upstream.Endpoint, "ws://") ||
		strings.HasPrefix(upstream.Endpoint, "wss://") ||
		strings.HasPrefix(upstream.Endpoint, "grpc://") ||
		strings.HasPrefix(upstream.Endpoint, "grpc+bds://") ||
		strings.HasPrefix(upstream.Endpoint, "grpcs://") {
		return nil, nil
	}

	endpoint, err := url.Parse(upstream.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream endpoint while converting to provider: %w", err)
	}

	vendorName := strings.Replace(endpoint.Scheme, "evm+", "", 1)
	settings, err := buildProviderSettings(vendorName, endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to convert upstream (id: %s) to provider: %w", upstream.Id, err)
	}

	// Create a copy of upstream config to apply to provider-created upstreams,
	// except Id and Endpoint, because they will be set by the provider.
	upsCfg := &UpstreamConfig{}
	*upsCfg = *upstream
	upsCfg.Endpoint = ""
	upsCfg.Id = ""

	id := upstream.Id
	// Generate a unique provider ID that includes the vendor name and a hash of the endpoint
	// This ensures that multiple instances of the same provider with different credentials
	// will have unique IDs
	if id == "" {
		id = vendorName + "-" + util.IncrementAndGetIndex("shorthand-provider-id", vendorName)
	}

	cfg := &ProviderConfig{
		Id:                 id,
		Vendor:             vendorName,
		Settings:           settings,
		UpstreamIdTemplate: "<PROVIDER>-<NETWORK>",
		Overrides: map[string]*UpstreamConfig{
			"*": upsCfg,
		},
	}
	if err := cfg.SetDefaults(upstream); err != nil {
		return nil, fmt.Errorf("failed to set defaults for provider: %w", err)
	}

	return cfg, nil
}

func buildProviderSettings(vendorName string, endpoint *url.URL) (VendorSettings, error) {
	switch vendorName {
	case "goldsky", "evm+goldsky":
		// goldsky://<secret>[?tier=<tier>] — the authority segment is the Edge
		// secret token (the host is always edge.goldsky.com). Falls back to a
		// ?secret= query param when the authority is empty.
		settings := VendorSettings{}
		if endpoint.Host != "" {
			settings["secret"] = endpoint.Host
		}
		if endpoint.RawQuery != "" {
			params, err := url.ParseQuery(endpoint.RawQuery)
			if err != nil {
				return nil, fmt.Errorf("failed to parse goldsky query parameters: %w", err)
			}
			if secret := params.Get("secret"); secret != "" {
				settings["secret"] = secret
			}
			if tier := params.Get("tier"); tier != "" {
				settings["tier"] = tier
			}
		}
		return settings, nil
	case "alchemy", "evm+alchemy":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "blastapi", "evm+blastapi":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "drpc", "evm+drpc":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "envio", "evm+envio":
		return VendorSettings{
			"rootDomain": endpoint.Host,
		}, nil
	case "etherspot", "evm+etherspot":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "infura", "evm+infura":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "llama", "evm+llama":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "pimlico", "evm+pimlico":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "thirdweb", "evm+thirdweb":
		return VendorSettings{
			"clientId": endpoint.Host,
		}, nil
	case "dwellir", "evm+dwellir":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "conduit", "evm+conduit":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "superchain", "evm+superchain":
		spec := endpoint.Host
		if endpoint.Path != "" && endpoint.Path != "/" {
			spec += endpoint.Path
		}
		return VendorSettings{
			"registryUrl": spec,
		}, nil
	case "tenderly", "evm+tenderly":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "quicknode", "evm+quicknode":
		settings := VendorSettings{
			"apiKey": endpoint.Host,
		}

		// Parse query parameters for tag filters
		if endpoint.RawQuery != "" {
			params, err := url.ParseQuery(endpoint.RawQuery)
			if err != nil {
				return nil, fmt.Errorf("failed to parse quicknode query parameters: %w", err)
			}

			// Parse tagIds - can be comma-separated or multiple values
			if tagIds := params.Get("tagIds"); tagIds != "" {
				// Split comma-separated values
				ids := strings.Split(tagIds, ",")
				if len(ids) == 1 {
					// Single value - try to parse as int
					if id, err := strconv.Atoi(strings.TrimSpace(ids[0])); err == nil {
						settings["tagIds"] = id
					}
				} else {
					// Multiple values - parse as int array
					intIds := make([]int, 0, len(ids))
					for _, idStr := range ids {
						if id, err := strconv.Atoi(strings.TrimSpace(idStr)); err == nil {
							intIds = append(intIds, id)
						}
					}
					if len(intIds) > 0 {
						settings["tagIds"] = intIds
					}
				}
			}

			// Parse tagLabels - can be comma-separated or multiple values
			if tagLabels := params.Get("tagLabels"); tagLabels != "" {
				// Split comma-separated values
				labels := strings.Split(tagLabels, ",")
				for i := range labels {
					labels[i] = strings.TrimSpace(labels[i])
				}
				if len(labels) == 1 {
					settings["tagLabels"] = labels[0]
				} else {
					settings["tagLabels"] = labels
				}
			}
		}

		return settings, nil
	case "chainstack", "evm+chainstack":
		settings := VendorSettings{
			"apiKey": endpoint.Host,
		}

		// Parse query parameters for additional filters
		if endpoint.RawQuery != "" {
			params, err := url.ParseQuery(endpoint.RawQuery)
			if err != nil {
				return nil, fmt.Errorf("failed to parse chainstack query parameters: %w", err)
			}
			for key, values := range params {
				if len(values) == 1 {
					settings[key] = values[0]
				} else {
					settings[key] = values
				}
			}
		}

		return settings, nil
	case "spectrum", "evm+spectrum":
		// Spectrum keys span two path segments: spectrum://<team>/<key>
		settings := VendorSettings{
			"apiKey": endpoint.Host + strings.TrimSuffix(endpoint.Path, "/"),
		}
		params, err := url.ParseQuery(endpoint.RawQuery)
		if err != nil {
			return nil, fmt.Errorf("failed to parse spectrum query parameters: %w", err)
		}
		for _, key := range []string{"host", "plan", "nodeType"} {
			if value := params.Get(key); value != "" {
				settings[key] = value
			}
		}
		return settings, nil
	case "onfinality", "evm+onfinality":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "blockpi", "evm+blockpi":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "ankr", "evm+ankr":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "satelink", "evm+satelink":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "blockdaemon", "evm+blockdaemon":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "willow", "evm+willow":
		return VendorSettings{
			"apiKey": endpoint.Host,
		}, nil
	case "erpc", "evm+erpc":
		settings := VendorSettings{
			"endpoint": "https://" + endpoint.Host + "/" + strings.TrimPrefix(endpoint.Path, "/"),
		}

		if endpoint.RawQuery != "" {
			params, err := url.ParseQuery(endpoint.RawQuery)
			if err != nil {
				return nil, fmt.Errorf("failed to parse erpc query parameters: %w", err)
			}

			if secret := params.Get("secret"); secret != "" {
				settings["secret"] = secret
			}
		}
		return settings, nil
	case "repository", "evm+repository":
		return VendorSettings{
			"repositoryUrl": "https://" + endpoint.Host + "/" + strings.TrimPrefix(endpoint.Path, "/") + "?" + endpoint.RawQuery,
		}, nil
	case "routemesh", "evm+routemesh":
		settings := VendorSettings{
			"baseURL": endpoint.Host,
		}
		// Extract apiKey from path: /rpc/<chainId>/<apiKey>
		// Path segments: ["", "rpc", "<chainId>", "<apiKey>"]
		pathParts := strings.Split(strings.TrimPrefix(endpoint.Path, "/"), "/")
		if len(pathParts) >= 3 && pathParts[0] == "rpc" {
			settings["apiKey"] = pathParts[2] // apiKey is the 3rd segment (index 2)
		} else {
			return nil, fmt.Errorf("routemesh endpoint path must be in format /rpc/<chainId>/<apiKey>, got: %s", endpoint.Path)
		}
		return settings, nil
	}

	return nil, fmt.Errorf("unsupported vendor name in vendor.settings: %s", vendorName)
}

func (n *NetworkDefaults) SetDefaults() error {
	if len(n.Failsafe) > 0 {
		for i, fs := range n.Failsafe {
			if err := fs.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
			}
		}
	}
	if n.SelectionPolicy != nil {
		if err := n.SelectionPolicy.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for selection policy: %w", err)
		}
	}
	if n.Evm != nil {
		if err := n.Evm.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for evm: %w", err)
		}
	}
	if n.Svm != nil {
		if err := n.Svm.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for svm: %w", err)
		}
	}
	if n.DirectiveDefaults != nil {
		if err := n.DirectiveDefaults.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for directive defaults: %w", err)
		}
	}

	return nil
}

func (d *DirectiveDefaultsConfig) SetDefaults() error {
	if d == nil {
		return nil
	}
	if d.EnforceHighestBlock == nil {
		d.EnforceHighestBlock = util.BoolPtr(true)
	}
	if d.EnforceGetLogsBlockRange == nil {
		d.EnforceGetLogsBlockRange = util.BoolPtr(true)
	}
	if d.EnforceNonNullTaggedBlocks == nil {
		d.EnforceNonNullTaggedBlocks = util.BoolPtr(true)
	}
	// Note: the deprecated data-integrity validation flags are intentionally NOT
	// defaulted on — data integrity is opt-in via the `integrity` config. An
	// explicitly-set deprecated flag is translated by migrateLegacyIntegrityChecks.
	return nil
}

func (p *ProviderConfig) SetDefaults(upsDefaults *UpstreamConfig) error {
	if p.Id == "" {
		p.Id = p.Vendor
	}
	if p.UpstreamIdTemplate == "" {
		p.UpstreamIdTemplate = "<PROVIDER>-<NETWORK>"
	}
	if p.Overrides != nil {
		for _, override := range p.Overrides {
			if err := override.SetDefaults(upsDefaults); err != nil {
				return fmt.Errorf("failed to set defaults for override: %w", err)
			}
		}
	}

	return nil
}

func (u *UpstreamConfig) ApplyDefaults(defaults *UpstreamConfig) error {
	if defaults == nil {
		return nil
	}

	if u.Endpoint == "" {
		u.Endpoint = defaults.Endpoint
	}
	if u.Type == "" {
		u.Type = defaults.Type
	}
	if u.VendorName == "" {
		u.VendorName = defaults.VendorName
	}
	// Inherit Tags from upstreamDefaults when this upstream specifies none.
	// All-or-nothing inheritance matches user expectations (the defaults are
	// a template; specifying any tag means "I want my own").
	if len(u.Tags) == 0 && len(defaults.Tags) > 0 {
		u.Tags = append(u.Tags[:0:0], defaults.Tags...)
	}
	if u.Failsafe == nil && defaults.Failsafe != nil {
		u.Failsafe = defaults.Failsafe
	}
	if u.RateLimitBudget == "" {
		u.RateLimitBudget = defaults.RateLimitBudget
	}
	if u.RateLimitAutoTune == nil {
		u.RateLimitAutoTune = defaults.RateLimitAutoTune
	}
	// IMPORTANT: Some of the configs must be copied vs referenced, because the object might be updated in runtime only for this specific upstream
	// TODO Should we refactor so this won't happen?
	if u.Evm == nil && defaults.Evm != nil {
		u.Evm = &EvmUpstreamConfig{
			ChainId:                 defaults.Evm.ChainId,
			NodeType:                defaults.Evm.NodeType,
			StatePollerInterval:     defaults.Evm.StatePollerInterval,
			StatePollerDebounce:     defaults.Evm.StatePollerDebounce,
			FinalizedPollerDebounce: defaults.Evm.FinalizedPollerDebounce,
			// Carried here rather than left to SetDefaults: by the time SetDefaults
			// runs, MaxAvailableRecentBlocks has already been copied onto this
			// upstream, and the legacy back-compat mapping would otherwise
			// synthesise a window from it and shadow the configured one.
			BlockAvailability: defaults.Evm.BlockAvailability.Copy(),
			// Only when no explicit window came with it. MaxAvailableRecentBlocks is
			// enforced as an independent second lower bound by
			// EvmAssertBlockAvailability, so carrying both would narrow the
			// configured window to whichever is smaller.
			MaxAvailableRecentBlocks: maxRecentBlocksFor(defaults.Evm),
		}
		if err := u.Evm.SetDefaults(defaults.Evm); err != nil {
			return fmt.Errorf("failed to set defaults for evm upstream: %w", err)
		}
	} else if u.Evm != nil && defaults.Evm != nil {
		if u.Evm.StatePollerInterval == 0 && defaults.Evm.StatePollerInterval != 0 {
			u.Evm.StatePollerInterval = defaults.Evm.StatePollerInterval
		}
		if u.Evm.StatePollerDebounce == 0 && defaults.Evm.StatePollerDebounce != 0 {
			u.Evm.StatePollerDebounce = defaults.Evm.StatePollerDebounce
		}
		if u.Evm.FinalizedPollerDebounce == 0 && defaults.Evm.FinalizedPollerDebounce != 0 {
			u.Evm.FinalizedPollerDebounce = defaults.Evm.FinalizedPollerDebounce
		}
		if u.Evm.StrictStatePollerInterval == nil && defaults.Evm.StrictStatePollerInterval != nil {
			v := *defaults.Evm.StrictStatePollerInterval
			u.Evm.StrictStatePollerInterval = &v
		}
		// Must precede the MaxAvailableRecentBlocks copy below: once that value is
		// inherited, this upstream is indistinguishable from one that set it itself,
		// and SetDefaults' legacy back-compat mapping would synthesise a window from
		// it that shadows the configured one.
		if u.Evm.BlockAvailability == nil && u.Evm.MaxAvailableRecentBlocks == 0 &&
			defaults.Evm.BlockAvailability != nil {
			u.Evm.BlockAvailability = defaults.Evm.BlockAvailability.Copy()
		}
		if u.Evm.MaxAvailableRecentBlocks == 0 && u.Evm.BlockAvailability == nil &&
			defaults.Evm.MaxAvailableRecentBlocks != 0 {
			u.Evm.MaxAvailableRecentBlocks = defaults.Evm.MaxAvailableRecentBlocks
		}
		if u.Evm.GetLogsAutoSplittingRangeThreshold == 0 && defaults.Evm.GetLogsAutoSplittingRangeThreshold != 0 {
			u.Evm.GetLogsAutoSplittingRangeThreshold = defaults.Evm.GetLogsAutoSplittingRangeThreshold
		}
		if u.Evm.TraceFilterAutoSplittingRangeThreshold == 0 && defaults.Evm.TraceFilterAutoSplittingRangeThreshold != 0 {
			u.Evm.TraceFilterAutoSplittingRangeThreshold = defaults.Evm.TraceFilterAutoSplittingRangeThreshold
		}
		if u.Evm.CallGasCap == 0 {
			u.Evm.CallGasCap = defaults.Evm.CallGasCap
		}
	}
	// Mirrors the evm branch above: upstreamDefaults.svm is a template, so an
	// upstream that omits its own `svm` block inherits the whole thing (copied,
	// not pointer-shared, per the IMPORTANT note above), and one with a partial
	// block fills only its empty fields. Without this, upstreamDefaults.svm was
	// silently dropped and every upstream had to repeat chain/cluster.
	//
	// Cluster IS inherited here, unlike mergeSvmNetworkDefaults where it is
	// network identity: on an upstream it only says "which cluster do I serve",
	// and a pool homogeneous across one cluster is the common case.
	if u.Svm == nil && defaults.Svm != nil {
		u.Svm = defaults.Svm.Copy()
	} else if u.Svm != nil && defaults.Svm != nil {
		if u.Svm.Chain == "" && defaults.Svm.Chain != "" {
			u.Svm.Chain = defaults.Svm.Chain
		}
		if u.Svm.Cluster == "" && defaults.Svm.Cluster != "" {
			u.Svm.Cluster = defaults.Svm.Cluster
		}
		// ponytail: CheckGenesisHash stays a plain bool — false is the zero
		// value and also the "skip the check" behavior, so only an opt-in true
		// is worth propagating. Make it *bool if a per-upstream opt-OUT of an
		// inherited true is ever needed.
		if defaults.Svm.CheckGenesisHash {
			u.Svm.CheckGenesisHash = true
		}
		if u.Svm.StatePollerDebounce == 0 && defaults.Svm.StatePollerDebounce != 0 {
			u.Svm.StatePollerDebounce = defaults.Svm.StatePollerDebounce
		}
		if u.Svm.BlockAvailability == nil && defaults.Svm.BlockAvailability != nil {
			u.Svm.BlockAvailability = defaults.Svm.BlockAvailability.Copy()
		}
		if u.Svm.SkipStatePoller == nil && defaults.Svm.SkipStatePoller != nil {
			v := *defaults.Svm.SkipStatePoller
			u.Svm.SkipStatePoller = &v
		}
	}
	if u.JsonRpc == nil && defaults.JsonRpc != nil {
		u.JsonRpc = &JsonRpcUpstreamConfig{
			SupportsBatch: defaults.JsonRpc.SupportsBatch,
			BatchMaxSize:  defaults.JsonRpc.BatchMaxSize,
			BatchMaxWait:  defaults.JsonRpc.BatchMaxWait,
			EnableGzip:    defaults.JsonRpc.EnableGzip,
			ProxyPool:     defaults.JsonRpc.ProxyPool,
			Headers:       defaults.JsonRpc.Headers,
		}
	}
	if u.Grpc == nil && defaults.Grpc != nil {
		u.Grpc = defaults.Grpc.Copy()
	}
	// Deprecated upstream integrity stub (never read at runtime) — copy from
	// defaults only so existing YAML keeps parsing.
	if u.Evm != nil && defaults.Evm != nil {
		if u.Evm.DeprecatedIntegrity == nil && defaults.Evm.DeprecatedIntegrity != nil {
			u.Evm.DeprecatedIntegrity = defaults.Evm.DeprecatedIntegrity.Copy()
		}
	}
	if u.AllowMethods == nil && defaults.AllowMethods != nil {
		u.AllowMethods = append([]string{}, defaults.AllowMethods...)
	}
	if u.IgnoreMethods == nil && defaults.IgnoreMethods != nil {
		u.IgnoreMethods = append([]string{}, defaults.IgnoreMethods...)
	}
	if u.AutoIgnoreUnsupportedMethods == nil && defaults.AutoIgnoreUnsupportedMethods != nil {
		u.AutoIgnoreUnsupportedMethods = defaults.AutoIgnoreUnsupportedMethods
	}
	// Routing — all-or-nothing inheritance matching the Tags pattern:
	// when this upstream omitted its own `routing` block, clone the
	// project-level `upstreamDefaults.routing` so it survives to runtime.
	// Cloning (not pointer-sharing) keeps each upstream independently
	// owned in case any later step mutates the matcher list. Inner
	// `*ScoreMultiplierConfig` entries are treated as immutable so the
	// pointers are reused.
	if u.Routing == nil && defaults.Routing != nil && defaults != u {
		cp := *defaults.Routing
		if defaults.Routing.ScoreMultipliers != nil {
			cp.ScoreMultipliers = append([]*ScoreMultiplierConfig{}, defaults.Routing.ScoreMultipliers...)
		}
		u.Routing = &cp
	}

	return nil
}

func (u *UpstreamConfig) SetDefaults(defaults *UpstreamConfig) error {
	if u.Id == "" {
		if u.VendorName == "" {
			epUrl, err := url.Parse(u.Endpoint)
			if err != nil {
				return fmt.Errorf("failed to parse endpoint: %w", err)
			}
			if util.IsNativeProtocol(u.Endpoint) {
				host := epUrl.Hostname()
				if host == "" {
					host = epUrl.Host
				}
				u.Id = host + "-" + util.IncrementAndGetIndex("shorthand-upstream-default-id", host)
			} else {
				u.Id = epUrl.Scheme + "-" + util.IncrementAndGetIndex("shorthand-upstream-default-id", epUrl.Scheme)
			}
		} else {
			u.Id = u.VendorName + "-" + util.IncrementAndGetIndex("shorthand-upstream-default-id", u.VendorName)
		}
	}
	if u.Type == "" {
		// TODO make actual calls to detect other types (solana, btc, etc)?
		u.Type = UpstreamTypeEvm
	}

	if len(u.Failsafe) > 0 {
		if defaults != nil && defaults.Failsafe != nil && len(defaults.Failsafe) > 0 {
			// Apply defaults to each failsafe config
			for i, fs := range u.Failsafe {
				// Find matching default by method/finality
				var defaultFs *FailsafeConfig
				for _, dfs := range defaults.Failsafe {
					// Match method using wildcard (if both are specified)
					methodMatch := true
					if dfs.MatchMethod != "" && fs.MatchMethod != "" {
						methodMatch, _ = WildcardMatch(dfs.MatchMethod, fs.MatchMethod)
					} else if dfs.MatchMethod != "" || fs.MatchMethod != "" {
						// If only one has a method specified, they don't match
						methodMatch = false
					}

					// Match finality (empty array means any finality)
					finalityMatch := MatchFinalities(dfs.MatchFinality, fs.MatchFinality)

					if methodMatch && finalityMatch {
						defaultFs = dfs
						break
					}
				}
				if defaultFs != nil {
					if err := fs.SetDefaults(defaultFs); err != nil {
						return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
					}
				} else {
					if err := fs.SetDefaults(nil); err != nil {
						return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
					}
				}
			}
		} else {
			// Apply nil defaults to each failsafe config
			for i, fs := range u.Failsafe {
				if err := fs.SetDefaults(nil); err != nil {
					return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
				}
			}
		}
	} else if defaults != nil && defaults.Failsafe != nil && len(defaults.Failsafe) > 0 {
		u.Failsafe = make([]*FailsafeConfig, len(defaults.Failsafe))
		for i, dfs := range defaults.Failsafe {
			u.Failsafe[i] = &FailsafeConfig{}
			*u.Failsafe[i] = *dfs
			if err := u.Failsafe[i].SetDefaults(dfs); err != nil {
				return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
			}
		}
	}

	if u.RateLimitAutoTune == nil && u.RateLimitBudget != "" {
		u.RateLimitAutoTune = &RateLimitAutoTuneConfig{}
	}
	if u.RateLimitAutoTune != nil {
		if err := u.RateLimitAutoTune.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for rate limit auto tune: %w", err)
		}
	}

	if u.Evm == nil {
		if strings.HasPrefix(string(u.Type), "evm") {
			u.Evm = &EvmUpstreamConfig{}
		}
	}
	if u.Evm != nil {
		if defaults != nil && defaults.Evm != nil {
			if err := u.Evm.SetDefaults(defaults.Evm); err != nil {
				return fmt.Errorf("failed to set defaults for evm: %w", err)
			}
		} else {
			if err := u.Evm.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for evm: %w", err)
			}
		}
	}

	if u.JsonRpc == nil {
		u.JsonRpc = &JsonRpcUpstreamConfig{}
	}
	if err := u.JsonRpc.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for json rpc: %w", err)
	}
	// By default if any allowed methods are specified, all other methods are ignored (unless ignoreMethods is explicitly defined by user)
	// Similar to how common network security policies work.
	if u.AllowMethods != nil {
		if u.IgnoreMethods == nil {
			u.IgnoreMethods = []string{"*"}
		}
	}

	return nil
}

// maxRecentBlocksFor returns the legacy MaxAvailableRecentBlocks to carry from a
// defaults template, which is none when that template also carries an explicit
// blockAvailability window. The two express the same lower bound but are enforced
// separately — EvmAssertBlockAvailability applies MaxAvailableRecentBlocks on top
// of the resolved bounds — so propagating both would clamp the configured window
// to whichever is smaller.
func maxRecentBlocksFor(defaults *EvmUpstreamConfig) int64 {
	if defaults == nil || defaults.BlockAvailability != nil {
		return 0
	}
	return defaults.MaxAvailableRecentBlocks
}

func (e *EvmUpstreamConfig) SetDefaults(defaults *EvmUpstreamConfig) error {
	if e.StatePollerInterval == 0 {
		if defaults != nil && defaults.StatePollerInterval != 0 {
			e.StatePollerInterval = defaults.StatePollerInterval
		} else {
			e.StatePollerInterval = Duration(30 * time.Second)
		}
	}
	if e.StatePollerDebounce == 0 && defaults != nil && defaults.StatePollerDebounce != 0 {
		e.StatePollerDebounce = defaults.StatePollerDebounce
	}
	if e.FinalizedPollerDebounce == 0 && defaults != nil && defaults.FinalizedPollerDebounce != 0 {
		e.FinalizedPollerDebounce = defaults.FinalizedPollerDebounce
	}
	// Static and provider-generated upstreams both inherit here. eth_getLogs
	// splits at each upstream's own threshold, so a provider upstream left at 0
	// sent whole ranges its vendor refuses.
	if e.GetLogsAutoSplittingRangeThreshold == 0 && defaults != nil {
		e.GetLogsAutoSplittingRangeThreshold = defaults.GetLogsAutoSplittingRangeThreshold
	}
	if e.TraceFilterAutoSplittingRangeThreshold == 0 && defaults != nil {
		e.TraceFilterAutoSplittingRangeThreshold = defaults.TraceFilterAutoSplittingRangeThreshold
	}
	if e.CallGasCap == 0 && defaults != nil {
		e.CallGasCap = defaults.CallGasCap
	}
	if e.SubscriptionSource == "" && defaults != nil {
		e.SubscriptionSource = defaults.SubscriptionSource
	}
	if e.NodeType == "" {
		if defaults != nil && defaults.NodeType != "" {
			e.NodeType = defaults.NodeType
		} else {
			e.NodeType = EvmNodeTypeUnknown
		}
	}

	// Inherit blockAvailability from upstreamDefaults when this upstream declares no
	// availability config of its own — neither the modern blockAvailability nor the
	// deprecated maxAvailableRecentBlocks. This is what makes the bound configurable
	// once per project (`projects[].upstreamDefaults.evm.blockAvailability`) instead
	// of repeated on every upstream. Copied, not shared: bounds are recomputed per
	// upstream at runtime against that upstream's own state poller.
	//
	// Runs before the MaxAvailableRecentBlocks defaulting below so the inherited
	// value wins over the NodeType-derived 128-block window, while an upstream that
	// sets either field explicitly keeps its own.
	if e.BlockAvailability == nil && e.MaxAvailableRecentBlocks == 0 &&
		defaults != nil && defaults.BlockAvailability != nil {
		e.BlockAvailability = defaults.BlockAvailability.Copy()
	}

	// Guarded on BlockAvailability being unset: EvmAssertBlockAvailability enforces
	// MaxAvailableRecentBlocks as a SECOND, independent lower bound on top of the
	// resolved bounds, so deriving it here next to an explicit window would silently
	// narrow that window to whichever is smaller — e.g. a configured 604800 reduced
	// to the 128 implied by `nodeType: full`.
	if e.MaxAvailableRecentBlocks == 0 && e.BlockAvailability == nil {
		if defaults != nil && defaults.MaxAvailableRecentBlocks != 0 {
			e.MaxAvailableRecentBlocks = defaults.MaxAvailableRecentBlocks
		} else {
			// @deprecated: NodeType-based defaults moved under blockAvailability bounds
			// Kept for back-compat in config only; runtime logic does not use NodeType.
			switch e.NodeType {
			case EvmNodeTypeFull:
				e.MaxAvailableRecentBlocks = 128
			}
		}
	}

	// Back-compat mapping: if blockAvailability not provided but legacy MaxAvailableRecentBlocks is set,
	// map it to lower.latestBlockMinus with updateRate=0 (freeze).
	if e.BlockAvailability == nil && e.MaxAvailableRecentBlocks > 0 {
		v := e.MaxAvailableRecentBlocks
		e.BlockAvailability = &EvmBlockAvailabilityConfig{
			Lower: &EvmAvailabilityBoundConfig{LatestBlockMinus: &v},
		}
	}

	// If NodeType==full and no lower bound specified anywhere, set a default window of 128 blocks.
	if e.BlockAvailability == nil && e.MaxAvailableRecentBlocks == 0 && e.NodeType == EvmNodeTypeFull {
		v := int64(128)
		e.BlockAvailability = &EvmBlockAvailabilityConfig{
			Lower: &EvmAvailabilityBoundConfig{LatestBlockMinus: &v},
		}
	}

	if e.SkipWhenSyncing == nil {
		if defaults != nil && defaults.SkipWhenSyncing != nil {
			e.SkipWhenSyncing = defaults.SkipWhenSyncing
		} else {
			e.SkipWhenSyncing = util.BoolPtr(false)
		}
	}

	if e.SkipSyncingCheck == nil {
		if defaults != nil && defaults.SkipSyncingCheck != nil {
			e.SkipSyncingCheck = defaults.SkipSyncingCheck
		} else {
			e.SkipSyncingCheck = util.BoolPtr(false)
		}
	}

	if e.SkipStatePoller == nil && defaults != nil && defaults.SkipStatePoller != nil {
		v := *defaults.SkipStatePoller
		e.SkipStatePoller = &v
	}

	if e.StrictStatePollerInterval == nil && defaults != nil && defaults.StrictStatePollerInterval != nil {
		v := *defaults.StrictStatePollerInterval
		e.StrictStatePollerInterval = &v
	}

	if e.PinLatestTag == nil && defaults != nil {
		e.PinLatestTag = defaults.PinLatestTag
	}

	if e.Multicall3 == nil && defaults != nil && defaults.Multicall3 != nil {
		v := *defaults.Multicall3
		e.Multicall3 = &v
	}
	if e.Multicall3 != nil {
		if e.Multicall3.MaxWait == 0 {
			e.Multicall3.MaxWait = Duration(10 * time.Millisecond)
		}
		if e.Multicall3.MaxCalls == 0 {
			e.Multicall3.MaxCalls = 20
		}
	}

	return nil
}

func (j *JsonRpcUpstreamConfig) SetDefaults() error {
	return nil
}

func (n *NetworkConfig) SetDefaults(upstreams []*UpstreamConfig, defaults *NetworkDefaults) error {
	if n.PollDemandCooldown <= 0 {
		n.PollDemandCooldown = Duration(DefaultPollDemandCooldown)
	}
	if defaults != nil {
		if n.RateLimitBudget == "" {
			n.RateLimitBudget = defaults.RateLimitBudget
		}
		if n.CacheKeySuffix == "" {
			n.CacheKeySuffix = defaults.CacheKeySuffix
		}
		if n.MaxClientBatchSize == nil && defaults.MaxClientBatchSize != nil {
			v := *defaults.MaxClientBatchSize
			n.MaxClientBatchSize = &v
		}
		if n.MaxResponseBytes == nil && defaults.MaxResponseBytes != nil {
			v := *defaults.MaxResponseBytes
			n.MaxResponseBytes = &v
		}
		if len(defaults.Failsafe) > 0 {
			if len(n.Failsafe) == 0 {
				n.Failsafe = make([]*FailsafeConfig, len(defaults.Failsafe))
				for i, fs := range defaults.Failsafe {
					n.Failsafe[i] = &FailsafeConfig{}
					*n.Failsafe[i] = *fs
				}
			} else {
				// Apply defaults to each failsafe config
				for i, fs := range n.Failsafe {
					// A default must cover every commitment selected by the network rule.
					defaultFs := &FailsafeConfig{
						MatchMethod: "*",
					}
					for _, dfs := range defaults.Failsafe {
						// Match method using wildcard (if both are specified)
						methodMatch := true
						if dfs.MatchMethod != "" && fs.MatchMethod != "" {
							methodMatch, _ = WildcardMatch(dfs.MatchMethod, fs.MatchMethod)
						} else if dfs.MatchMethod != "" || fs.MatchMethod != "" {
							// If only one has a method specified, they don't match
							methodMatch = false
						}

						// Match finality (empty array means any finality)
						finalityMatch := MatchFinalities(dfs.MatchFinality, fs.MatchFinality)

						commitmentMatch := len(dfs.MatchCommitment) == 0
						if !commitmentMatch && len(fs.MatchCommitment) > 0 {
							commitmentMatch = true
							for _, commitment := range fs.MatchCommitment {
								if !slices.Contains(dfs.MatchCommitment, commitment) {
									commitmentMatch = false
									break
								}
							}
						}
						if methodMatch && finalityMatch && commitmentMatch {
							defaultFs = dfs
							break
						}
					}
					if defaultFs != nil {
						if err := fs.SetDefaults(defaultFs); err != nil {
							return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
						}
					}
				}
			}
		} else if len(n.Failsafe) > 0 {
			// Apply system default to each failsafe config
			for i, fs := range n.Failsafe {
				if err := fs.SetDefaults(nil); err != nil {
					return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
				}
			}
		}
		if n.SelectionPolicy == nil && defaults.SelectionPolicy != nil {
			n.SelectionPolicy = &SelectionPolicyConfig{}
			*n.SelectionPolicy = *defaults.SelectionPolicy
		}
		if n.DirectiveDefaults == nil && defaults.DirectiveDefaults != nil {
			n.DirectiveDefaults = &DirectiveDefaultsConfig{}
			*n.DirectiveDefaults = *defaults.DirectiveDefaults
		}
		if n.Multiplexing == nil && defaults.Multiplexing != nil {
			v := *defaults.Multiplexing
			n.Multiplexing = &v
		}
		if n.Failover == nil && defaults.Failover != nil {
			cp := *defaults.Failover
			if defaults.Failover.OnDefaultsExhausted != nil {
				v := *defaults.Failover.OnDefaultsExhausted
				cp.OnDefaultsExhausted = &v
			}
			n.Failover = &cp
		}
		if n.Evm != nil && defaults.Evm != nil {
			if n.Evm.Integrity == nil && defaults.Evm.Integrity != nil {
				n.Evm.Integrity = &EvmIntegrityConfig{}
				*n.Evm.Integrity = *defaults.Evm.Integrity
			}
			if n.Evm.FallbackStatePollerDebounce == 0 && defaults.Evm.FallbackStatePollerDebounce != 0 {
				n.Evm.FallbackStatePollerDebounce = defaults.Evm.FallbackStatePollerDebounce
			}
			if n.Evm.HeadClockMinInterval == 0 && defaults.Evm.HeadClockMinInterval != 0 {
				n.Evm.HeadClockMinInterval = defaults.Evm.HeadClockMinInterval
			}
			if n.Evm.DynamicBlockTimeDebounceMultiplier == nil && defaults.Evm.DynamicBlockTimeDebounceMultiplier != nil {
				n.Evm.DynamicBlockTimeDebounceMultiplier = defaults.Evm.DynamicBlockTimeDebounceMultiplier
			}
			if n.Evm.FinalizedDebounceDepthMultiplier == nil && defaults.Evm.FinalizedDebounceDepthMultiplier != nil {
				n.Evm.FinalizedDebounceDepthMultiplier = defaults.Evm.FinalizedDebounceDepthMultiplier
			}
			if n.Evm.BlockUnavailableDelayMultiplier == nil && defaults.Evm.BlockUnavailableDelayMultiplier != nil {
				n.Evm.BlockUnavailableDelayMultiplier = defaults.Evm.BlockUnavailableDelayMultiplier
			}
			if n.Evm.FallbackFinalityDepth == 0 && defaults.Evm.FallbackFinalityDepth != 0 {
				n.Evm.FallbackFinalityDepth = defaults.Evm.FallbackFinalityDepth
			}
			if n.Evm.GetLogsMaxAllowedAddresses == 0 && defaults.Evm.GetLogsMaxAllowedAddresses != 0 {
				n.Evm.GetLogsMaxAllowedAddresses = defaults.Evm.GetLogsMaxAllowedAddresses
			}
			if n.Evm.GetLogsMaxAllowedTopics == 0 && defaults.Evm.GetLogsMaxAllowedTopics != 0 {
				n.Evm.GetLogsMaxAllowedTopics = defaults.Evm.GetLogsMaxAllowedTopics
			}
			if n.Evm.GetLogsSplitOnError == nil && defaults.Evm.GetLogsSplitOnError != nil {
				n.Evm.GetLogsSplitOnError = defaults.Evm.GetLogsSplitOnError
			}
			if n.Evm.GetLogsMaxAllowedRange == 0 && defaults.Evm.GetLogsMaxAllowedRange != 0 {
				n.Evm.GetLogsMaxAllowedRange = defaults.Evm.GetLogsMaxAllowedRange
			}
			if n.Evm.CallGasCap == 0 {
				n.Evm.CallGasCap = defaults.Evm.CallGasCap
			}
			if n.Evm.CallGasCapQuorum == 0 {
				n.Evm.CallGasCapQuorum = defaults.Evm.CallGasCapQuorum
			}
			if n.Evm.GetLogsSplitConcurrency == 0 && defaults.Evm.GetLogsSplitConcurrency != 0 {
				n.Evm.GetLogsSplitConcurrency = defaults.Evm.GetLogsSplitConcurrency
			}
			if n.Evm.GetLogsSplitNetworkConcurrency == 0 && defaults.Evm.GetLogsSplitNetworkConcurrency != 0 {
				n.Evm.GetLogsSplitNetworkConcurrency = defaults.Evm.GetLogsSplitNetworkConcurrency
			}
			if n.Evm.GetLogsMaxAllowedBatchRange == 0 && defaults.Evm.GetLogsMaxAllowedBatchRange != 0 {
				n.Evm.GetLogsMaxAllowedBatchRange = defaults.Evm.GetLogsMaxAllowedBatchRange
			}
			if n.Evm.GetLogsMaxResponseBytes == 0 && defaults.Evm.GetLogsMaxResponseBytes != 0 {
				n.Evm.GetLogsMaxResponseBytes = defaults.Evm.GetLogsMaxResponseBytes
			}
			if n.Evm.TraceFilterSplitOnError == nil && defaults.Evm.TraceFilterSplitOnError != nil {
				n.Evm.TraceFilterSplitOnError = defaults.Evm.TraceFilterSplitOnError
			}
			if n.Evm.TraceFilterSplitConcurrency == 0 && defaults.Evm.TraceFilterSplitConcurrency != 0 {
				n.Evm.TraceFilterSplitConcurrency = defaults.Evm.TraceFilterSplitConcurrency
			}
			if n.Evm.ServedTip == nil && defaults.Evm.ServedTip != nil {
				cp := *defaults.Evm.ServedTip
				n.Evm.ServedTip = &cp
			}
			if n.Evm.ChainTracker == nil && defaults.Evm.ChainTracker != nil {
				cp := *defaults.Evm.ChainTracker
				n.Evm.ChainTracker = &cp
			}
			if n.Evm.VirtualFilters == nil && defaults.Evm.VirtualFilters != nil {
				cp := *defaults.Evm.VirtualFilters
				n.Evm.VirtualFilters = &cp
			}
			if n.Evm.SafeBlockSource == "" {
				n.Evm.SafeBlockSource = defaults.Evm.SafeBlockSource
			}
			if n.Evm.EmptyResultConfidence == 0 && defaults.Evm.EmptyResultConfidence != 0 {
				n.Evm.EmptyResultConfidence = defaults.Evm.EmptyResultConfidence
			}
			if n.Evm.ShortCircuitFutureBlocks == nil && defaults.Evm.ShortCircuitFutureBlocks != nil {
				n.Evm.ShortCircuitFutureBlocks = defaults.Evm.ShortCircuitFutureBlocks
			}
			for method, on := range defaults.Evm.LocalAnswers {
				if _, set := n.Evm.LocalAnswers[method]; !set {
					if n.Evm.LocalAnswers == nil {
						n.Evm.LocalAnswers = make(map[string]bool, len(defaults.Evm.LocalAnswers))
					}
					n.Evm.LocalAnswers[method] = on
				}
			}
		} else if n.Evm == nil && defaults.Evm != nil && n.Svm == nil && n.Architecture != ArchitectureSvm {
			// Copy EVM defaults only onto networks that are (or can become) EVM.
			// Without the SVM guard, a mixed project with networkDefaults.evm
			// would inject an evm block into every svm network — and the
			// architecture derivation below checks n.Evm BEFORE n.Svm, silently
			// flipping an `svm:`-authored network to architecture=evm.
			n.Evm = &EvmNetworkConfig{}
			*n.Evm = *defaults.Evm
		}
		if n.Svm != nil && defaults.Svm != nil {
			mergeSvmNetworkDefaults(n.Svm, defaults.Svm)
		}
		if n.Evm != nil {
			if err := n.Evm.SetDefaults(); err != nil {
				return fmt.Errorf("failed to set defaults for evm network config: %w", err)
			}
		}
	} else if len(n.Failsafe) > 0 {
		// Apply system default to each failsafe config
		for i, fs := range n.Failsafe {
			if err := fs.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for failsafe[%d]: %w", i, err)
			}
		}
	}

	if n.Architecture == "" {
		if n.Evm != nil {
			n.Architecture = "evm"
		} else if n.Svm != nil {
			n.Architecture = ArchitectureSvm
		}
	}

	if n.Architecture == "evm" && n.Evm == nil {
		n.Evm = &EvmNetworkConfig{}
	}
	if n.Architecture == ArchitectureSvm && n.Svm == nil {
		n.Svm = &SvmNetworkConfig{}
	}

	// Apply methods defaults
	if n.Methods == nil {
		n.Methods = &MethodsConfig{}
	}
	if err := n.Methods.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for methods: %w", err)
	}

	if n.Evm != nil {
		if err := n.Evm.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for network evm config: %w", err)
		}
	}
	if n.Svm != nil {
		if err := n.Svm.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for network svm config: %w", err)
		}
	}

	if len(upstreams) > 0 {
		anyUpstreamInFallbackTier := slices.ContainsFunc(upstreams, func(u *UpstreamConfig) bool {
			return u.HasTag(TagTierFallback)
		})
		if anyUpstreamInFallbackTier && n.SelectionPolicy == nil {
			defCfg := NewDefaultNetworkConfig(upstreams)
			n.SelectionPolicy = defCfg.SelectionPolicy
		}
	}
	if n.SelectionPolicy != nil {
		if err := n.SelectionPolicy.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for selection policy: %w", err)
		}
	}

	// Always ensure DirectiveDefaults exists and has proper defaults
	if n.DirectiveDefaults == nil {
		n.DirectiveDefaults = &DirectiveDefaultsConfig{}
	}

	// Backward compatibility: migrate old EvmIntegrityConfig to DirectiveDefaultsConfig
	// User's explicit old config values take precedence over defaults
	if n.Evm != nil && n.Evm.Integrity != nil {
		integrity := n.Evm.Integrity
		// Only migrate if the user hasn't explicitly set the new directive
		if n.DirectiveDefaults.EnforceHighestBlock == nil && integrity.EnforceHighestBlock != nil {
			n.DirectiveDefaults.EnforceHighestBlock = integrity.EnforceHighestBlock
		}
		if n.DirectiveDefaults.EnforceGetLogsBlockRange == nil && integrity.EnforceGetLogsBlockRange != nil {
			n.DirectiveDefaults.EnforceGetLogsBlockRange = integrity.EnforceGetLogsBlockRange
		}
		if n.DirectiveDefaults.EnforceNonNullTaggedBlocks == nil && integrity.EnforceNonNullTaggedBlocks != nil {
			n.DirectiveDefaults.EnforceNonNullTaggedBlocks = integrity.EnforceNonNullTaggedBlocks
		}
	}

	if err := n.DirectiveDefaults.SetDefaults(); err != nil {
		return err
	}

	// Backward compatibility: translate the deprecated per-check data-integrity
	// validation flags (DirectiveDefaults.Validate*/Enforce*) into the integrity
	// config. They used to enable specific checks; the module now selects checks
	// via the integrity block. The user's explicit integrity config wins per id.
	migrateLegacyIntegrityChecks(n)

	return nil
}

// migrateLegacyIntegrityChecks maps the deprecated DirectiveDefaults validation
// flags onto the network's integrity check set. This is the only place that
// knows the old flag→check mapping; the runtime sees only the integrity config.
func migrateLegacyIntegrityChecks(n *NetworkConfig) {
	dd := n.DirectiveDefaults
	if dd == nil {
		return
	}
	legacy := map[string]*bool{
		"bloomMatch":                  dd.DeprecatedValidateLogsBloomMatch,
		"bloomEmptiness":              dd.DeprecatedValidateLogsBloomEmptiness,
		"logIndexContiguity":          dd.DeprecatedEnforceLogIndexStrictIncrements,
		"transactionsRootConsistency": dd.DeprecatedValidateTransactionsRoot,
		"headerFieldShapes":           dd.DeprecatedValidateHeaderFieldLengths,
		"txFieldUniqueness":           dd.DeprecatedValidateTransactionFields,
		"txBlockInfo":                 dd.DeprecatedValidateTransactionBlockInfo,
		"txHashUniqueness":            dd.DeprecatedValidateTxHashUniqueness,
		"transactionIndexConsistency": dd.DeprecatedValidateTransactionIndex,
		"logFieldShapes":              dd.DeprecatedValidateLogFields,
	}
	for id, flag := range legacy {
		if flag == nil || !*flag {
			continue
		}
		if n.Integrity == nil {
			n.Integrity = &IntegrityConfig{}
		}
		if n.Integrity.Checks == nil {
			n.Integrity.Checks = map[string]*IntegrityCheckConfig{}
		}
		if _, exists := n.Integrity.Checks[id]; !exists { // explicit config wins
			enabled := true
			n.Integrity.Checks[id] = &IntegrityCheckConfig{Enabled: &enabled}
		}
	}
}

const DefaultEvmFinalityDepth = 1024
const DefaultDynamicBlockTimeDebounceMultiplier = 0.7
const DefaultFinalizedDebounceDepthMultiplier = 0.05
const DefaultBlockUnavailableDelayMultiplier = 1.0

// DefaultToleratedBlockHeadRollback is the tolerance (in blocks) applied when a
// freshly observed block head is behind the stored one: decreases within the
// tolerance are noise from lagging providers and are ignored, while larger
// decreases are a genuine correction (a deep reorg, or a previously recorded
// bogus sample) and are accepted. Shared by the state-poller shared counters
// and the health tracker so both layers converge on the same head.
const DefaultToleratedBlockHeadRollback = 1024

// DefaultServedTipQuorum is how many eligible upstreams must have a block
// before the network serves it as "latest"/"finalized" (ServedTipQuorum).
// Two keeps a lone far-ahead head out of every multi-upstream ballot, while a
// ballot reduced to one voter (benched peers, a one-upstream network) still
// serves that voter's head.
const DefaultServedTipQuorum = 2

// DefaultEmptyResultMaxAttempts bounds retries when the requested data isn't on the
// upstream yet (absent/unverified-empty lookups, pending tx-lookups, and
// ErrUpstreamBlockUnavailable): one original attempt + one retry after ~one block.
// Separate from MaxAttempts, which governs genuine-error failover.
const DefaultEmptyResultMaxAttempts = 2

// mergeSvmNetworkDefaults copies project-level SVM defaults into a network config.
// Cluster is never copied — it is network identity (like chainId for EVM), so one
// networkDefaults.svm block can front many clusters. Everything else is policy and
// inherits. (Still true after the pointer fields below were added: neither of them
// is identity.)
//
// Pointer fields are copied on nil, not on zero. An operator writing
// `enforceBlockAvailability: false` or `maxFinalizedSlotLag: 0` under
// networkDefaults.svm means it; a zero-test would silently drop exactly the
// disable switch they asked for. Values are copied, not pointer-shared, so two
// networks inheriting the same default cannot alias one another (matches the
// evm.servedTip clone above).
func mergeSvmNetworkDefaults(dst, defaults *SvmNetworkConfig) {
	if dst == nil || defaults == nil {
		return
	}
	if dst.Chain == "" && defaults.Chain != "" {
		dst.Chain = defaults.Chain
	}
	if dst.Commitment == "" && defaults.Commitment != "" {
		dst.Commitment = defaults.Commitment
	}
	if dst.StatePollerDebounce.Duration() == 0 && defaults.StatePollerDebounce.Duration() != 0 {
		dst.StatePollerDebounce = defaults.StatePollerDebounce
	}
	if dst.MaxFinalizedSlotLag == nil && defaults.MaxFinalizedSlotLag != nil {
		v := *defaults.MaxFinalizedSlotLag
		dst.MaxFinalizedSlotLag = &v
	}
	if dst.EnforceBlockAvailability == nil && defaults.EnforceBlockAvailability != nil {
		v := *defaults.EnforceBlockAvailability
		dst.EnforceBlockAvailability = &v
	}
	// SkipProcessedSlotProbe is a plain bool (default false = poll). Only an
	// opt-in true is worth propagating — same shape as upstream
	// CheckGenesisHash. A per-network opt-OUT of an inherited true would need
	// *bool; not required today.
	if defaults.SkipProcessedSlotProbe {
		dst.SkipProcessedSlotProbe = true
	}
}

// SetDefaults populates SVM-network config fields that were left empty.
// Called from NetworkConfig.SetDefaults so every production-loaded config
// ends up with the same values operators would get by opting in.
//
// Commitment is intentionally NOT defaulted here: the commitment-injection
// hook is a no-op when SvmNetworkConfig.Commitment is empty (the caller's
// commitment or the upstream's server-side default wins), which is the
// correct behavior when an operator hasn't opted in.
func (s *SvmNetworkConfig) SetDefaults() error {
	if s == nil {
		return nil
	}
	// 400ms matches one Solana slot. Polling more often buys no fresher data
	// and burns upstream quota; polling less often means our state lags the
	// cluster by more than a slot.
	if s.StatePollerDebounce.Duration() == 0 {
		s.StatePollerDebounce = Duration(400 * time.Millisecond)
	}
	// 100 slots (~40s) matches MaxShredInsertSlotLagThreshold so the consensus
	// slot-lag filter and the per-upstream health check use the same staleness
	// bar. Operators can widen, tighten, or set 0 to disable the filter — hence
	// the nil test: only an omitted value takes the default. This is the ONLY
	// place the default is materialized, so readers downstream of SetDefaults
	// can just test `lag != nil && *lag > 0`.
	if s.MaxFinalizedSlotLag == nil {
		v := MaxShredInsertSlotLagThreshold
		s.MaxFinalizedSlotLag = &v
	}
	return nil
}

// Default bounds for eRPC-managed EVM virtual filters.
const (
	DefaultVirtualFilterTtl          = 5 * time.Minute
	DefaultVirtualFilterMaxBlockSpan = int64(1000)
	DefaultVirtualFilterReorgWindow  = 32
)

// SetDefaults fills the reorg window (32 blocks) and maxBackfill (5m).
func (c *EvmChainTrackerConfig) SetDefaults() {
	if c.ReorgWindow == 0 {
		c.ReorgWindow = 32
	}
	if c.MaxBackfill == 0 {
		c.MaxBackfill = Duration(5 * time.Minute)
	}
}

// SetDefaults fills virtual-filter bounds. ReorgWindow stays 0 when unset so
// networks inheriting virtualFilters from networkDefaults automatically adopt
// their own evm.chainTracker.reorgWindow (falling back to 32 at runtime).
func (c *EvmVirtualFiltersConfig) SetDefaults() {
	if c.Ttl == 0 {
		c.Ttl = Duration(DefaultVirtualFilterTtl)
	}
	if c.MaxBlockSpan == 0 {
		c.MaxBlockSpan = DefaultVirtualFilterMaxBlockSpan
	}
	if c.FollowCacheHead == nil {
		c.FollowCacheHead = util.BoolPtr(true)
	}
}

func (e *EvmNetworkConfig) SetDefaults() error {
	if e.FallbackFinalityDepth == 0 {
		e.FallbackFinalityDepth = DefaultEvmFinalityDepth
	}
	if e.DynamicBlockTimeDebounceMultiplier == nil {
		d := DefaultDynamicBlockTimeDebounceMultiplier
		e.DynamicBlockTimeDebounceMultiplier = &d
	}
	if e.FinalizedDebounceDepthMultiplier == nil {
		d := DefaultFinalizedDebounceDepthMultiplier
		e.FinalizedDebounceDepthMultiplier = &d
	}
	if e.BlockUnavailableDelayMultiplier == nil {
		d := DefaultBlockUnavailableDelayMultiplier
		e.BlockUnavailableDelayMultiplier = &d
	}
	if e.EmptyResultConfidence == 0 {
		// Default: an empty point-lookup is retryable only for blocks at/below the
		// latest head; a block above the head isn't produced yet → return it empty.
		e.EmptyResultConfidence = AvailbilityConfidenceBlockHead
	}
	if e.MaxFutureBlockRetryDistance != nil {
		log.Warn().Msg("config: evm.maxFutureBlockRetryDistance is deprecated and ignored; use evm.emptyResultConfidence (blockHead|finalizedBlock) instead")
		e.MaxFutureBlockRetryDistance = nil
	}
	if e.ChainTracker == nil {
		e.ChainTracker = &EvmChainTrackerConfig{}
	} else {
		cp := *e.ChainTracker
		e.ChainTracker = &cp
	}
	e.ChainTracker.SetDefaults()
	if e.VirtualFilters != nil {
		cp := *e.VirtualFilters
		cp.SetDefaults()
		e.VirtualFilters = &cp
	}
	if e.Integrity == nil {
		e.Integrity = &EvmIntegrityConfig{}
	}
	if err := e.Integrity.SetDefaults(); err != nil {
		return err
	}

	// Defaults for network-level getLogs controls
	if e.GetLogsMaxAllowedRange == 0 {
		e.GetLogsMaxAllowedRange = 30_000
	}
	if e.GetLogsSplitOnError == nil {
		e.GetLogsSplitOnError = util.BoolPtr(true)
	}
	if e.GetLogsSplitConcurrency == 0 {
		e.GetLogsSplitConcurrency = 10
	}

	// Defaults for network-level trace_filter controls.
	// TraceFilterSplitOnError intentionally defaults to nil (off) — this is a
	// new feature and preserving existing behavior requires operator opt-in.
	if e.TraceFilterSplitConcurrency == 0 {
		e.TraceFilterSplitConcurrency = 10
	}

	if e.MarkEmptyAsErrorMethods != nil {
		log.Warn().Msg("config: evm.markEmptyAsErrorMethods is deprecated and ignored; result presence classification now governs absent vs present values natively")
		e.MarkEmptyAsErrorMethods = nil
	}

	return nil
}

func (i *EvmIntegrityConfig) SetDefaults() error {
	if i.EnforceHighestBlock == nil {
		i.EnforceHighestBlock = util.BoolPtr(true)
	}
	if i.EnforceGetLogsBlockRange == nil {
		i.EnforceGetLogsBlockRange = util.BoolPtr(true)
	}
	if i.EnforceNonNullTaggedBlocks == nil {
		i.EnforceNonNullTaggedBlocks = util.BoolPtr(true)
	}
	return nil
}

func (f *FailsafeConfig) SetDefaults(defaults *FailsafeConfig) error {
	// Set default for MatchMethod if empty
	if f.MatchMethod == "" {
		if defaults != nil && defaults.MatchMethod != "" {
			f.MatchMethod = defaults.MatchMethod
		} else {
			f.MatchMethod = "*" // Default to match any method
		}
	}

	if f.Timeout != nil {
		if defaults != nil && defaults.Timeout != nil {
			if err := f.Timeout.SetDefaults(defaults.Timeout); err != nil {
				return err
			}
		} else {
			if err := f.Timeout.SetDefaults(nil); err != nil {
				return err
			}
		}
	} else if defaults != nil && defaults.Timeout != nil {
		f.Timeout = &TimeoutPolicyConfig{}
		if err := f.Timeout.SetDefaults(defaults.Timeout); err != nil {
			return fmt.Errorf("failed to set defaults for timeout: %w", err)
		}
	}
	if f.Retry != nil {
		if defaults != nil && defaults.Retry != nil {
			if err := f.Retry.SetDefaults(defaults.Retry); err != nil {
				return fmt.Errorf("failed to set defaults for retry: %w", err)
			}
		} else {
			if err := f.Retry.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for retry: %w", err)
			}
		}
	} else if defaults != nil && defaults.Retry != nil {
		f.Retry = &RetryPolicyConfig{}
		if err := f.Retry.SetDefaults(defaults.Retry); err != nil {
			return fmt.Errorf("failed to set defaults for retry: %w", err)
		}
	}
	if f.Hedge != nil {
		if defaults != nil && defaults.Hedge != nil {
			if err := f.Hedge.SetDefaults(defaults.Hedge); err != nil {
				return fmt.Errorf("failed to set defaults for hedge: %w", err)
			}
		} else {
			if err := f.Hedge.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for hedge: %w", err)
			}
		}
	} else if defaults != nil && defaults.Hedge != nil {
		f.Hedge = &HedgePolicyConfig{}
		if err := f.Hedge.SetDefaults(defaults.Hedge); err != nil {
			return fmt.Errorf("failed to set defaults for hedge: %w", err)
		}
	}
	if f.CircuitBreaker != nil {
		if defaults != nil && defaults.CircuitBreaker != nil {
			if err := f.CircuitBreaker.SetDefaults(defaults.CircuitBreaker); err != nil {
				return fmt.Errorf("failed to set defaults for circuit breaker: %w", err)
			}
		} else {
			if err := f.CircuitBreaker.SetDefaults(nil); err != nil {
				return fmt.Errorf("failed to set defaults for circuit breaker: %w", err)
			}
		}
	} else if defaults != nil && defaults.CircuitBreaker != nil {
		f.CircuitBreaker = &CircuitBreakerPolicyConfig{}
		if err := f.CircuitBreaker.SetDefaults(defaults.CircuitBreaker); err != nil {
			return fmt.Errorf("failed to set defaults for circuit breaker: %w", err)
		}
	}
	if f.Consensus != nil {
		if err := f.Consensus.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for consensus: %w", err)
		}
	}

	return nil
}

func (t *TimeoutPolicyConfig) SetDefaults(defaults *TimeoutPolicyConfig) error {
	if defaults == nil || defaults.Duration.IsZero() {
		return nil
	}
	if t.Duration.IsZero() {
		t.Duration = defaults.Duration.Copy()
		return nil
	}
	t.Duration.inheritFrom(defaults.Duration)
	return nil
}

func (r *RetryPolicyConfig) SetDefaults(defaults *RetryPolicyConfig) error {
	if r.MaxAttempts == 0 {
		if defaults != nil && defaults.MaxAttempts != 0 {
			r.MaxAttempts = defaults.MaxAttempts
		} else {
			r.MaxAttempts = 3
		}
	}
	if r.BackoffFactor == 0 {
		if defaults != nil && defaults.BackoffFactor != 0 {
			r.BackoffFactor = defaults.BackoffFactor
		} else {
			r.BackoffFactor = 1.2
		}
	}
	if r.BackoffMaxDelay == 0 {
		if defaults != nil && defaults.BackoffMaxDelay != 0 {
			r.BackoffMaxDelay = defaults.BackoffMaxDelay
		} else {
			r.BackoffMaxDelay = Duration(3 * time.Second)
		}
	}
	if r.Delay == 0 {
		if defaults != nil && defaults.Delay != 0 {
			r.Delay = defaults.Delay
		} else {
			r.Delay = Duration(0 * time.Millisecond)
		}
	}
	if r.Jitter == 0 {
		if defaults != nil && defaults.Jitter != 0 {
			r.Jitter = defaults.Jitter
		} else {
			r.Jitter = Duration(0 * time.Millisecond)
		}
	}
	// Backward compat: migrate deprecated EmptyResultIgnore → EmptyResultAccept
	if r.EmptyResultIgnore != nil {
		if r.EmptyResultAccept == nil {
			r.EmptyResultAccept = r.EmptyResultIgnore
		}
		log.Warn().Msg("config: retry.emptyResultIgnore is deprecated and has been migrated into retry.emptyResultAccept; please update your config")
		r.EmptyResultIgnore = nil
	}
	// Backward compat (config-loading only): deprecated blockUnavailableDelay was merged
	// into emptyResultDelay (same purpose). Migrate an old value over, then clear the
	// legacy field so nothing downstream ever reads it.
	if r.BlockUnavailableDelay > 0 {
		if r.EmptyResultDelay == 0 {
			r.EmptyResultDelay = r.BlockUnavailableDelay
		}
		log.Warn().Msg("config: retry.blockUnavailableDelay is deprecated and has been merged into retry.emptyResultDelay; please update your config")
		r.BlockUnavailableDelay = 0
	}
	// Inherit from defaults
	if r.EmptyResultAccept == nil && defaults != nil {
		if defaults.EmptyResultAccept != nil {
			r.EmptyResultAccept = defaults.EmptyResultAccept
		} else if defaults.EmptyResultIgnore != nil {
			r.EmptyResultAccept = defaults.EmptyResultIgnore
		}
	}

	// "Data not available yet" (empty/missing-data/block-unavailable) retries are all
	// capped here — default one original + one retry (~one block apart). Separate from
	// MaxAttempts, which governs genuine-error failover.
	if r.EmptyResultMaxAttempts == 0 {
		if defaults != nil && defaults.EmptyResultMaxAttempts != 0 {
			r.EmptyResultMaxAttempts = defaults.EmptyResultMaxAttempts
		} else {
			r.EmptyResultMaxAttempts = DefaultEmptyResultMaxAttempts
		}
	}

	// EmptyResultDelay inherits from defaults if provided, no hardcoded fallback.
	// When not set, the regular delay settings are used for empty result retries.
	if r.EmptyResultDelay == 0 && defaults != nil && defaults.EmptyResultDelay != 0 {
		r.EmptyResultDelay = defaults.EmptyResultDelay
	}
	if r.EmptyResultRecheckCache == nil && defaults != nil && defaults.EmptyResultRecheckCache != nil {
		r.EmptyResultRecheckCache = defaults.EmptyResultRecheckCache
	}

	return nil
}

// Hedge policy defaults: Min floors at 100ms (prevents hedges firing
// before the primary has a real chance) and Max ceilings at 999s
// (effectively unbounded but defensive). MaxCount defaults to 1.
const (
	defaultHedgeMinDelay = 100 * time.Millisecond
	defaultHedgeMaxDelay = 999 * time.Second
)

func (h *HedgePolicyConfig) SetDefaults(defaults *HedgePolicyConfig) error {
	if h.Delay == nil {
		h.Delay = &AdaptiveDuration{}
	}
	var defDelay *AdaptiveDuration
	if defaults != nil {
		defDelay = defaults.Delay
	}
	h.Delay.inheritFrom(defDelay)
	if h.Delay.Min == 0 {
		h.Delay.Min = Duration(defaultHedgeMinDelay)
	}
	if h.Delay.Max == 0 {
		h.Delay.Max = Duration(defaultHedgeMaxDelay)
	}

	if h.MaxCount == 0 {
		if defaults != nil && defaults.MaxCount != 0 {
			h.MaxCount = defaults.MaxCount
		} else {
			h.MaxCount = 1
		}
	}
	if h.SkipTags == nil && defaults != nil && len(defaults.SkipTags) > 0 {
		h.SkipTags = make([]string, len(defaults.SkipTags))
		copy(h.SkipTags, defaults.SkipTags)
	}
	if !h.skipOnRetrySet && !h.SkipOnRetry && defaults != nil && defaults.SkipOnRetry {
		h.SkipOnRetry = true
	}
	if !h.stopOnFastFailureSet && !h.StopOnFastFailure && defaults != nil && defaults.StopOnFastFailure {
		h.StopOnFastFailure = true
	}

	return nil
}

func (c *CircuitBreakerPolicyConfig) SetDefaults(defaults *CircuitBreakerPolicyConfig) error {
	if c.FailureThresholdCount == 0 {
		if defaults != nil && defaults.FailureThresholdCount != 0 {
			c.FailureThresholdCount = defaults.FailureThresholdCount
		} else {
			c.FailureThresholdCount = 20
		}
	}
	if c.FailureThresholdCapacity == 0 {
		if defaults != nil && defaults.FailureThresholdCapacity != 0 {
			c.FailureThresholdCapacity = defaults.FailureThresholdCapacity
		} else {
			c.FailureThresholdCapacity = 80
		}
	}
	if c.SuccessThresholdCapacity == 0 {
		if defaults != nil && defaults.SuccessThresholdCapacity != 0 {
			c.SuccessThresholdCapacity = defaults.SuccessThresholdCapacity
		} else {
			c.SuccessThresholdCapacity = 200
		}
	}
	if c.HalfOpenAfter == 0 {
		if defaults != nil && defaults.HalfOpenAfter != 0 {
			c.HalfOpenAfter = defaults.HalfOpenAfter
		} else {
			c.HalfOpenAfter = Duration(5 * time.Minute)
		}
	}
	if c.SuccessThresholdCount == 0 {
		if defaults != nil && defaults.SuccessThresholdCount != 0 {
			c.SuccessThresholdCount = defaults.SuccessThresholdCount
		} else {
			c.SuccessThresholdCount = 8
		}
	}
	if c.SuccessThresholdCapacity == 0 {
		if defaults != nil && defaults.SuccessThresholdCapacity != 0 {
			c.SuccessThresholdCapacity = defaults.SuccessThresholdCapacity
		} else {
			c.SuccessThresholdCapacity = 10
		}
	}

	return nil
}

func (c *ConsensusPolicyConfig) SetDefaults() error {
	if c.MaxParticipants == 0 {
		c.MaxParticipants = 5
	}
	if c.AgreementThreshold == 0 {
		c.AgreementThreshold = 2
	}
	if c.DisputeBehavior == "" {
		c.DisputeBehavior = ConsensusDisputeBehaviorReturnError
	}
	if c.LowParticipantsBehavior == "" {
		c.LowParticipantsBehavior = ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult
	}
	if c.DisputeLogLevel == "" {
		c.DisputeLogLevel = "warn"
	}
	if c.IgnoreFields == nil {
		c.IgnoreFields = map[string][]string{
			"eth_getLogs": {
				"*.blockTimestamp",
			},
			"eth_getTransactionReceipt": {
				"blockTimestamp",
				"logs.*.blockTimestamp",
			},
			"eth_getBlockReceipts": {
				"*.blockTimestamp",
				"*.logs.*.blockTimestamp",
			},
		}
		// SVM: RpcResponse-enveloped methods carry {context:{slot,apiVersion},value:…}.
		// context.slot is the slot the node answered at — it differs across healthy
		// upstreams on virtually every call, and context.apiVersion differs across
		// mixed validator versions. Without ignoring them, consensus registers
		// dissent on identical values and SVM consensus is unusable out of the box.
		// The value payload itself is still fully compared. Method names are
		// Solana-only, so these entries are inert for EVM networks.
		for _, m := range []string{
			"getAccountInfo",
			"getBalance",
			"getBlockProduction",
			"getFeeForMessage",
			"getLargestAccounts",
			"getLatestBlockhash",
			"getMultipleAccounts",
			"getProgramAccounts", // enveloped only with withContext:true; ignore paths are no-ops otherwise
			"getRecentBlockhash", // deprecated but still served by older validators
			"getSignatureStatuses",
			"getStakeActivation", // removed in agave v2; harmless for older nodes
			"getStakeMinimumDelegation",
			"getSupply",
			"getTokenAccountBalance",
			"getTokenAccountsByDelegate",
			"getTokenAccountsByOwner",
			"getTokenLargestAccounts",
			"getTokenSupply",
			"isBlockhashValid",
			"simulateTransaction",
		} {
			c.IgnoreFields[m] = []string{"context.slot", "context.apiVersion"}
		}
	}
	if c.PreferNonEmpty == nil {
		c.PreferNonEmpty = util.BoolPtr(true)
	}
	if c.PreferLargerResponses == nil {
		c.PreferLargerResponses = util.BoolPtr(false)
	}

	// Wait-cap defaults: adaptive p50 with bounds. Once any non-empty
	// response is in, give the rest at most ~typical_response_time more;
	// when only empties have arrived, wait a bit longer for a real answer
	// to land. Both clamp at [5ms, 1s] to keep tail latency bounded
	// even when the latency distribution is degenerate.
	if c.MaxWaitOnResult == nil {
		c.MaxWaitOnResult = &AdaptiveDuration{
			Quantile: 0.5,
			Min:      Duration(5 * time.Millisecond),
			Max:      Duration(1 * time.Second),
		}
	}
	if c.MaxWaitOnEmpty == nil {
		c.MaxWaitOnEmpty = &AdaptiveDuration{
			Quantile: 0.9,
			Min:      Duration(50 * time.Millisecond),
			Max:      Duration(2 * time.Second),
		}
	}

	// Destination defaults
	if c.MisbehaviorsDestination != nil {
		if err := c.MisbehaviorsDestination.SetDefaults(); err != nil {
			return fmt.Errorf("consensus.misbehaviorsDestination defaults: %w", err)
		}
	}

	// Custom-policy selector defaults. EvalTimeout bounds the per-request eval;
	// ConsensusDefaultEvalTimeout is well beyond the observed per-eval cost yet
	// still fails closed fast if an operator function runs away.
	if c.CustomPolicy != nil {
		if c.CustomPolicy.EvalTimeout == 0 {
			c.CustomPolicy.EvalTimeout = Duration(ConsensusDefaultEvalTimeout)
		}
	}

	// Named policies omit cacheableResponses → false. Stamp before extends so
	// a child that omits the field does not inherit a base's true — including
	// extends: default (inline omit→true) and named→named where the base
	// explicitly set true. Named omit always means uncacheable unless the
	// operator opts in on that named entry. Circle posture: weaker grades
	// like fallback stay out of the shared cache by default.
	for _, p := range c.Policies {
		if p != nil && p.CacheableResponses == nil {
			p.CacheableResponses = util.BoolPtr(false)
		}
	}

	// Resolve one-level extends on named policies before applying defaults so
	// each runtime policy is fully merged (feature §2). Unknown base / nested
	// extends are load-time errors.
	if err := c.resolveNamedPolicyExtends(); err != nil {
		return err
	}

	// Inline / fail-closed default omit → true (open cache write under
	// defaultAllow). Named policies already carry an explicit value from the
	// pre-extends stamp or the operator.
	if c.CacheableResponses == nil {
		c.CacheableResponses = util.BoolPtr(true)
	}

	// Named policies are full consensus configs; apply the same defaults so a
	// selected policy behaves identically to an inline one. Selection is
	// top-level only, so any nested CustomPolicy/Policies on a named policy is
	// inert — we intentionally do not recurse into it.
	for name, p := range c.Policies {
		if p == nil {
			continue
		}
		if err := p.SetDefaults(); err != nil {
			return fmt.Errorf("consensus.policies[%q] defaults: %w", name, err)
		}
		// Named policies already carry CacheableResponses from the pre-extends
		// stamp (or an explicit operator value). Nested SetDefaults does not
		// clear a non-nil pointer, so no post-restore is needed.
	}

	return nil
}

// resolveNamedPolicyExtends merges each named policy that sets `extends` onto
// a one-level base (another named policy, or "default" = this inline block).
// The named entry is replaced in place with the fully resolved config; Extends
// is cleared. Nested extends (base itself declares extends) and unknown bases
// are errors. Policies without extends are left untouched (stock defaults).
func (c *ConsensusPolicyConfig) resolveNamedPolicyExtends() error {
	if len(c.Policies) == 0 {
		return nil
	}

	// Pass 1 — validate against the pre-resolve graph so map iteration order
	// cannot clear a base's Extends before a child is checked. Also reject a
	// nested selection surface here: overlay + strip would otherwise clear
	// customPolicy/policies before Validate sees them (SetDefaults runs first).
	for name, child := range c.Policies {
		if child == nil {
			continue
		}
		if child.CustomPolicy != nil || len(child.Policies) > 0 {
			return fmt.Errorf("consensus.policies[%q] must not itself define customPolicy or policies: selection happens once at the top level", name)
		}
		baseName := strings.TrimSpace(child.Extends)
		if baseName == "" {
			continue
		}
		if baseName == ConsensusDefaultPolicyName {
			continue
		}
		b, ok := c.Policies[baseName]
		if !ok || b == nil {
			return fmt.Errorf("consensus.policies[%q].extends references unknown base %q", name, baseName)
		}
		if strings.TrimSpace(b.Extends) != "" {
			return fmt.Errorf("consensus.policies[%q].extends %q is itself an extends policy; only one-level extends is supported in v1", name, baseName)
		}
	}

	// Pass 2 — merge.
	for name, child := range c.Policies {
		if child == nil {
			continue
		}
		baseName := strings.TrimSpace(child.Extends)
		if baseName == "" {
			continue
		}

		var base *ConsensusPolicyConfig
		switch baseName {
		case ConsensusDefaultPolicyName:
			// Inline block as base — strip selection surface so the child cannot
			// inherit customPolicy/policies/extends.
			base = c.Copy()
			base.CustomPolicy = nil
			base.Policies = nil
			base.Extends = ""
		default:
			b := c.Policies[baseName]
			base = b.Copy()
			base.CustomPolicy = nil
			base.Policies = nil
			base.Extends = ""
		}

		overlayConsensusPolicy(base, child)
		base.Extends = ""
		base.CustomPolicy = nil
		base.Policies = nil
		c.Policies[name] = base
	}
	return nil
}

// overlayConsensusPolicy copies child's set fields onto base (child wins).
// Pointer / map / slice fields treat non-nil (including empty requiredParticipants
// []) as set; scalar zeros are treated as unset so an omitted field keeps the
// base value.
func overlayConsensusPolicy(base, child *ConsensusPolicyConfig) {
	if child.MaxParticipants != 0 {
		base.MaxParticipants = child.MaxParticipants
	}
	if child.AgreementThreshold != 0 {
		base.AgreementThreshold = child.AgreementThreshold
	}
	if child.DisputeBehavior != "" {
		base.DisputeBehavior = child.DisputeBehavior
	}
	if child.LowParticipantsBehavior != "" {
		base.LowParticipantsBehavior = child.LowParticipantsBehavior
	}
	if child.PunishMisbehavior != nil {
		base.PunishMisbehavior = child.PunishMisbehavior.Copy()
	}
	if child.DisputeLogLevel != "" {
		base.DisputeLogLevel = child.DisputeLogLevel
	}
	if child.IgnoreFields != nil {
		base.IgnoreFields = make(map[string][]string, len(child.IgnoreFields))
		for method, fields := range child.IgnoreFields {
			base.IgnoreFields[method] = append([]string(nil), fields...)
		}
	}
	if child.PreferNonEmpty != nil {
		v := *child.PreferNonEmpty
		base.PreferNonEmpty = &v
	}
	if child.PreferLargerResponses != nil {
		v := *child.PreferLargerResponses
		base.PreferLargerResponses = &v
	}
	if child.CacheableResponses != nil {
		v := *child.CacheableResponses
		base.CacheableResponses = &v
	}
	if child.MisbehaviorsDestination != nil {
		base.MisbehaviorsDestination = child.MisbehaviorsDestination.Copy()
	}
	if child.PreferHighestValueFor != nil {
		base.PreferHighestValueFor = make(map[string][]string, len(child.PreferHighestValueFor))
		for method, fields := range child.PreferHighestValueFor {
			base.PreferHighestValueFor[method] = append([]string(nil), fields...)
		}
	}
	if child.BlockEvidenceFields != nil {
		base.BlockEvidenceFields = make(map[string][]string, len(child.BlockEvidenceFields))
		for method, fields := range child.BlockEvidenceFields {
			base.BlockEvidenceFields[method] = append([]string(nil), fields...)
		}
	}
	if child.fireAndForgetSet {
		base.FireAndForget = child.FireAndForget
		base.fireAndForgetSet = true
	}
	if child.lazyParticipantsSet {
		base.LazyParticipants = child.LazyParticipants
		base.lazyParticipantsSet = true
	}
	if child.TiebreakerDelay != nil {
		base.TiebreakerDelay = child.TiebreakerDelay.Copy()
	}
	if child.MaxWaitOnResult != nil {
		base.MaxWaitOnResult = child.MaxWaitOnResult.Copy()
	}
	if child.MaxWaitOnEmpty != nil {
		base.MaxWaitOnEmpty = child.MaxWaitOnEmpty.Copy()
	}
	// nil = unset (keep base); non-nil including empty slice = explicit clear/replace.
	if child.RequiredParticipants != nil {
		base.RequiredParticipants = make([]*ConsensusRequiredParticipant, len(child.RequiredParticipants))
		for i, rp := range child.RequiredParticipants {
			if rp == nil {
				continue
			}
			rpCopy := *rp
			base.RequiredParticipants[i] = &rpCopy
		}
	}
}

// SetDefaults applies defaults for misbehavior export destination
func (c *MisbehaviorsDestinationConfig) SetDefaults() error {
	// Default type: file
	if c.Type == "" {
		c.Type = MisbehaviorsDestinationTypeFile
	}
	// Default file pattern handled in resolver at use-site; keep here for explicitness
	if c.FilePattern == "" {
		// Include {instanceId} so concurrent replicas cannot PutObject-overwrite
		// the same key when threshold flushes share a millisecond.
		c.FilePattern = "{timestampMs}-{instanceId}-{method}-{networkId}"
	}
	// S3 defaults
	if c.Type == MisbehaviorsDestinationTypeS3 {
		if c.S3 == nil {
			c.S3 = &S3FlushConfig{}
		}
		if c.S3.MaxRecords == 0 {
			c.S3.MaxRecords = 100
		}
		if c.S3.MaxSize == 0 {
			c.S3.MaxSize = 1 * 1024 * 1024 // 1MB
		}
		if c.S3.FlushInterval == 0 {
			c.S3.FlushInterval = Duration(60 * time.Second)
		}
		if c.S3.ContentType == "" {
			c.S3.ContentType = "application/jsonl"
		}
		// Region left empty → picked from env/IMDS by SDK; keep as-is
	}
	return nil
}

func (r *RateLimitAutoTuneConfig) SetDefaults() error {
	if r.Enabled == nil {
		r.Enabled = util.BoolPtr(true)
	}
	if r.AdjustmentPeriod == 0 {
		r.AdjustmentPeriod = Duration(1 * time.Minute)
	}
	if r.ErrorRateThreshold == 0 {
		r.ErrorRateThreshold = 0.1
	}
	if r.IncreaseFactor == 0 {
		r.IncreaseFactor = 1.05
	}
	if r.DecreaseFactor == 0 {
		r.DecreaseFactor = 0.95
	}
	if r.MaxBudget == 0 {
		r.MaxBudget = 100000
	}

	return nil
}

// DefaultSelectionPolicySource is the fallback JS used when a user has not
// supplied `selectionPolicy.eval`. It is a placeholder until Phase 5.15
// embeds the real default policy from `internal/policy/default_policy.js`.
const DefaultSelectionPolicySource = `(upstreams, ctx) => upstreams`

func (c *SelectionPolicyConfig) SetDefaults() error {
	if c.EvalInterval == 0 {
		// 15s default — the JS interpreter doesn't need sub-second
		// re-evaluation for production-stable ranking. With the
		// default `scoreMetricsWindowSize: 1m` you get 4 quantile
		// samples per window — enough for stable rankings without
		// between-tick flicker. The probeExcluded re-admission flow
		// (`minSamplesWindow: 60s`) lines up too. See the
		// selection-policies docs "Advanced tuning" section.
		//
		// Tests requiring sub-second eval reactivity to observe
		// policy decisions inside their assertion windows MUST set
		// `EvalInterval` explicitly (most already do; the few that
		// relied on the implicit 1s default were updated when this
		// default moved to 15s).
		c.EvalInterval = Duration(15 * time.Second)
	}
	if c.EvalTimeout == 0 {
		c.EvalTimeout = Duration(100 * time.Millisecond)
	}
	// Resolve EvalScope. `evalScope` is the canonical knob; the
	// `evalPerMethod` / `evalPerFinality` pointer-bool fields are a
	// config-load-time alias kept so older YAML/TS configs from main
	// keep working when users upgrade. After SetDefaults the bool
	// fields are NILED OUT — engine + downstream code only consult
	// EvalScope. The boundary lives entirely in the config layer.
	//
	// Pointer-typed bools let us distinguish three states:
	//   nil          → key absent
	//   *(false)     → key explicitly false
	//   *(true)      → key explicitly true
	// Explicit-false counts as "operator set the key" for purposes of
	// the "both alias and canonical set" branch below — operator
	// intent is unambiguous either way.
	aliasMethodSet := c.EvalPerMethod != nil
	aliasFinalitySet := c.EvalPerFinality != nil
	aliasMethod := aliasMethodSet && *c.EvalPerMethod
	aliasFinality := aliasFinalitySet && *c.EvalPerFinality

	if c.EvalScope == "" {
		// No explicit evalScope — translate from the alias bools (or
		// fall back to the default `network`).
		switch {
		case aliasMethod && aliasFinality:
			c.EvalScope = EvalScopeNetworkMethodFinality
		case aliasMethod:
			c.EvalScope = EvalScopeNetworkMethod
		case aliasFinality:
			c.EvalScope = EvalScopeNetworkFinality
		default:
			c.EvalScope = EvalScopeNetwork
		}
	}
	// If BOTH evalScope and the alias bools are set, evalScope wins
	// (it's the canonical surface). No warning — silent translation
	// is the contract for the alias path.
	switch c.EvalScope {
	case EvalScopeNetworkMethodFinality, EvalScopeNetworkMethod, EvalScopeNetworkFinality, EvalScopeNetwork:
		// Valid; clear the alias fields so no downstream consumer
		// can accidentally read stale data.
		c.EvalPerMethod = nil
		c.EvalPerFinality = nil
	default:
		return fmt.Errorf("selectionPolicy.evalScope=%q: must be one of "+
			"network / network-method / network-finality / network-method-finality",
			c.EvalScope)
	}
	_ = aliasMethodSet
	_ = aliasFinalitySet
	if c.EvalFunc == "" {
		c.EvalFunc = DefaultSelectionPolicySource
	}
	c.EvalFuncOriginal = c.EvalFunc

	// TS-loaded configs put the function on `globalThis.__erpcFns[id]`
	// inside every pool runtime (via the user-script primer) — EvalFunc
	// just carries the lookup id. No `sobek.Compile` here: the
	// engine resolves the function natively from the runtime where the
	// user's whole TS module evaluated, so closures + helpers stay
	// intact. See loadConfigFromTypescript.
	if IsTSFunctionSentinel(c.EvalFunc) {
		c.CompiledProgram = nil
		return nil
	}

	program, err := CompileProgram(c.EvalFunc)
	if err != nil {
		return fmt.Errorf("failed to compile selectionPolicy.evalFunc: %w", err)
	}
	c.CompiledProgram = program

	return nil
}

func (a *AuthConfig) SetDefaults() error {
	if a.Strategies != nil {
		for _, strategy := range a.Strategies {
			if err := strategy.SetDefaults(); err != nil {
				return fmt.Errorf("failed to set defaults for auth strategy: %w", err)
			}
		}
	}

	return nil
}

func (s *AuthStrategyConfig) SetDefaults() error {
	if s.Type == AuthTypeNetwork && s.Network == nil {
		s.Network = &NetworkStrategyConfig{}
	}
	if s.Network != nil {
		if err := s.Network.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for network strategy: %w", err)
		}
	}

	if s.Type == AuthTypeSecret && s.Secret == nil {
		s.Secret = &SecretStrategyConfig{}
	}
	if s.Secret != nil {
		s.Type = AuthTypeSecret
		if err := s.Secret.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for secret strategy: %w", err)
		}
	}
	if s.Type == AuthTypeDatabase && s.Database == nil {
		s.Database = &DatabaseStrategyConfig{}
	}
	if s.Database != nil {
		s.Type = AuthTypeDatabase
		if err := s.Database.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for database strategy: %w", err)
		}
	}

	if s.Type == AuthTypeJwt && s.Jwt == nil {
		s.Jwt = &JwtStrategyConfig{}
	}
	if s.Jwt != nil {
		s.Type = AuthTypeJwt
		if err := s.Jwt.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for jwt strategy: %w", err)
		}
	}

	if s.Type == AuthTypeSiwe && s.Siwe == nil {
		s.Siwe = &SiweStrategyConfig{}
	}
	if s.Siwe != nil {
		s.Type = AuthTypeSiwe
		if err := s.Siwe.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for siwe strategy: %w", err)
		}
	}

	return nil
}

func (s *DatabaseStrategyConfig) SetDefaults() error {
	if s.Connector == nil {
		s.Connector = &ConnectorConfig{}
	}

	if s.Cache == nil {
		s.Cache = &DatabaseStrategyCacheConfig{}
	}

	if s.Retry == nil {
		s.Retry = &DatabaseRetryConfig{}
	}
	if s.FailOpen == nil {
		s.FailOpen = &DatabaseFailOpenConfig{}
	}

	if s.Cache.TTL == nil {
		defaultTTL := time.Hour
		s.Cache.TTL = &defaultTTL
	}

	if s.Cache.MaxSize == nil {
		defaultMaxSize := int64(10000)
		s.Cache.MaxSize = &defaultMaxSize
	}

	if s.Cache.MaxCost == nil {
		defaultMaxCost := int64(1 << 30) // 1GB
		s.Cache.MaxCost = &defaultMaxCost
	}

	if s.Cache.NumCounters == nil {
		defaultNumCounters := int64(100000)
		s.Cache.NumCounters = &defaultNumCounters
	}

	if err := s.Retry.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for database retry: %w", err)
	}
	if err := s.FailOpen.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for database failOpen: %w", err)
	}

	if s.MaxWait == 0 {
		s.MaxWait = Duration(1 * time.Second)
	}

	return s.Connector.SetDefaults(connectorScopeAuth)
}

func (r *DatabaseRetryConfig) SetDefaults() error {
	if r.MaxAttempts <= 0 {
		r.MaxAttempts = 3
	}
	if r.BaseBackoff.Duration() == 0 {
		r.BaseBackoff = Duration(100 * time.Millisecond)
	}
	return nil
}

func (f *DatabaseFailOpenConfig) SetDefaults() error {
	// Disabled by default
	// Only set userId default; keep Enabled as-is
	if f.UserId == "" {
		f.UserId = "emergency-failopen"
	}
	return nil
}

func (s *SecretStrategyConfig) SetDefaults() error {
	return nil
}

func (j *JwtStrategyConfig) SetDefaults() error {
	if j.RateLimitBudgetClaimName == "" {
		j.RateLimitBudgetClaimName = "rlm"
	}
	if j.VerificationJwksUrl != "" && j.VerificationJwksRefreshInterval == 0 {
		j.VerificationJwksRefreshInterval = Duration(time.Hour)
	}
	return nil
}

func (s *SiweStrategyConfig) SetDefaults() error {
	return nil
}

func (n *NetworkStrategyConfig) SetDefaults() error {
	return nil
}

func (r *RateLimiterConfig) SetDefaults() error {
	if r.Store == nil {
		r.Store = &RateLimitStoreConfig{}
	}
	if err := r.Store.SetDefaults(); err != nil {
		return fmt.Errorf("failed to set defaults for rate limit store: %w", err)
	}
	if len(r.Budgets) > 0 {
		for _, budget := range r.Budgets {
			if err := budget.SetDefaults(); err != nil {
				return fmt.Errorf("failed to set defaults for rate limit budget: %w", err)
			}
		}
	}

	return nil
}

func (r *RateLimitStoreConfig) SetDefaults() error {
	if r.Driver == "" {
		r.Driver = "memory"
	}
	if r.Driver == "redis" {
		if r.Redis == nil {
			r.Redis = &RedisConnectorConfig{}
		}
		if err := r.Redis.SetDefaults(); err != nil {
			return fmt.Errorf("failed to set defaults for redis connector: %w", err)
		}
		if r.OnFailure == "" {
			r.OnFailure = RateLimitStoreFailureAllow
		}
	}
	return nil
}

func (b *RateLimitBudgetConfig) SetDefaults() error {
	if len(b.Rules) > 0 {
		for _, rule := range b.Rules {
			if err := rule.SetDefaults(); err != nil {
				return fmt.Errorf("failed to set defaults for rate limit rule: %w", err)
			}
		}
	}

	return nil
}

func (r *RateLimitRuleConfig) SetDefaults() error {
	// Default to 'second' when period is unset or invalid
	switch r.Period {
	case RateLimitPeriodSecond, RateLimitPeriodMinute, RateLimitPeriodHour, RateLimitPeriodDay,
		RateLimitPeriodWeek, RateLimitPeriodMonth, RateLimitPeriodYear:
		// ok
	default:
		r.Period = RateLimitPeriodSecond
	}
	if r.Method == "" {
		r.Method = "*"
	}

	return nil
}

func (c *CORSConfig) SetDefaults() error {
	if c.AllowedOrigins == nil {
		c.AllowedOrigins = []string{"*"}
	}
	if c.AllowedMethods == nil {
		c.AllowedMethods = []string{"GET", "POST", "OPTIONS"}
	}
	if c.AllowedHeaders == nil {
		c.AllowedHeaders = []string{
			"content-type",
			"authorization",
			"x-erpc-secret-token",
		}
	}
	if c.AllowCredentials == nil {
		c.AllowCredentials = util.BoolPtr(false)
	}
	if c.MaxAge == 0 {
		c.MaxAge = 3600
	}

	return nil
}

// NewDefaultNetworkConfig builds an empty NetworkConfig. Selection-policy
// defaults are now applied uniformly by `SelectionPolicyConfig.SetDefaults`,
// so this helper no longer auto-attaches a fallback-group policy. Users who
// want a non-trivial policy must declare `selectionPolicy.eval` explicitly,
// or rely on the translator (Phase 12) to synthesize one from legacy fields.
func NewDefaultNetworkConfig(upstreams []*UpstreamConfig) *NetworkConfig {
	return &NetworkConfig{}
}
