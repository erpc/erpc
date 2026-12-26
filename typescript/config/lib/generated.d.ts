import type { LogLevel, Duration, ByteSize, ConnectorDriverType as TsConnectorDriverType, ConnectorConfig as TsConnectorConfig, UpstreamType as TsUpstreamType, NetworkArchitecture as TsNetworkArchitecture, AuthType as TsAuthType, AuthStrategyConfig as TsAuthStrategyConfig, EvmNetworkConfigForDefaults as TsEvmNetworkConfigForDefaults, SvmNetworkConfigForDefaults as TsSvmNetworkConfigForDefaults, SelectionPolicyEvalFunction } from "./types";
/**
 * AdaptiveDuration describes a duration that may be static, derived from a
 * per-method latency quantile, or both. It's the reusable building block
 * for any failsafe knob that wants "fixed base + adaptive component
 * clamped between min/max" semantics — currently consensus wait caps,
 * with timeout/hedge supporting it as an alternative entry-point.
 * Resolution rules:
 * 	final = Base + adaptive
 * where `adaptive` is:
 *   - `qt.GetQuantile(Quantile)` when Quantile > 0 and quantile data exists
 *   - `Min` (the floor) when Quantile > 0 but quantile data is cold (no
 *     observations yet) — this gives a sensible non-zero cap immediately
 *     after boot
 *   - `0` when Quantile is unset
 * After `Base + adaptive`, the result is clamped to [Min, Max] when those
 * are set. A nil or all-zero AdaptiveDuration returns 0 (the caller treats
 * that as "no cap" / "disabled").
 * Wire format accepts both shorthand and object form:
 * 	caps: 500ms                                   # shorthand: Base only
 * 	caps: { base: 500ms }                         # explicit Base
 * 	caps: { quantile: 0.5, min: 5ms, max: 1s }    # quantile with bounds
 * 	caps: { base: 100ms, quantile: 0.9, max: 2s } # combined
 */
export interface AdaptiveDuration {
    base?: Duration;
    quantile?: number;
    min?: Duration;
    max?: Duration;
}
/**
 * ArchitectureHandler abstracts all architecture-specific pipeline hooks.
 * Each architecture (evm, svm, …) registers exactly one handler via its package init().
 * Pipeline files dispatch through the registry — they never need to change for a new chain.
 */
export type ArchitectureHandler = any;
export declare const UpstreamTypeEvm: UpstreamType;
/**
 * HeadNeed is what a head Ask must produce (spec §6.8); the Ask's pace
 * is the oldest evidence that meets it.
 */
export type HeadNeed = number;
/**
 * HeadNeedNumber: a fresh number; a shared counter whose report is
 * younger than the pace meets it.
 */
export declare const HeadNeedNumber: HeadNeed;
/**
 * HeadNeedHash: a hash vote; only a local fetch sent within the pace
 * meets it.
 */
export declare const HeadNeedHash: HeadNeed;
/**
 * HeadNeedFork: a hash need whose answer is fresh evidence of the
 * node's head, whatever its earlier votes say (spec §6.3 fork poll):
 * only a fork fetch meets it, sent after the Ask at pace 0, else
 * within the pace.
 */
export declare const HeadNeedFork: HeadNeed;
/**
 * AskReason is a head Ask's caller, the reason label of
 * erpc_head_ask_total (spec §6.8, §17).
 */
export type AskReason = string;
/**
 * AskClock: a lane's block clock (spec §6.8); every such fetch is a
 * fire erpc_head_clock_total counts by kind.
 */
export declare const AskClock: AskReason;
/**
 * AskPoll: the latest part of an upstream's full poll, every
 * statePollerInterval; a head the upstream pushed or a clock fetch
 * within the interval meets it, within the interval plus a block, at
 * most two intervals, while the clock has a turn of the upstream
 * planned (ClockTurn).
 */
export declare const AskPoll: AskReason;
export declare const AskRefusal: AskReason;
export declare const AskSettle: AskReason;
/**
 * AskOutcome is how a head Ask was met, the outcome label of
 * erpc_head_ask_total (spec §17).
 */
export type AskOutcome = string;
/**
 * AskFetched: the Ask started a fetch.
 */
export declare const AskFetched: AskOutcome;
/**
 * AskSharedFresh: the shared counter met a number need.
 */
export declare const AskSharedFresh: AskOutcome;
/**
 * AskInflight: a local fetch sent within the pace met it, in flight
 * or answered.
 */
export declare const AskInflight: AskOutcome;
/**
 * AskBackoff: the upstream backs off; nothing was fetched.
 */
export declare const AskBackoff: AskOutcome;
/**
 * AskPushed: a head the upstream pushed within the pace met its
 * poll's latest part; nothing was fetched.
 */
export declare const AskPushed: AskOutcome;
/**
 * HeadAnswer is what a head Ask gives its caller: the fetch's one
 * outcome, the same for every waiter.
 */
export interface HeadAnswer {
    outcome: AskOutcome;
    /**
     * Block is the upstream's latest counter after the outcome.
     */
    block: number;
    /**
     * At is when the evidence that met the Ask was taken: the meeting
     * fetch's send, or the shared counter's report; zero with no evidence
     * (backoff, a fork fetch queued and not yet sent).
     */
    at: any;
    /**
     * Next is when an Ask at the same pace may fetch again: the meeting
     * fetch's send plus the pace or its backed-off cadence, the longer;
     * zero when it may now.
     */
    next: any;
}
/**
 * EvmHeader is a latest header past intake check 0, parsed once where it
 * was fetched: the evm package's SourceHeader.
 */
export type EvmHeader = any;
export type EvmUpstream = Upstream;
/**
 * EvmStateProvenWriter is the OPTIONAL, separately-asserted surface the
 * integrity state prober records proofs through. The proven head is telemetry
 * (the state-proven block / proven-lag gauges), never a routing input.
 * Deliberately NOT part of EvmUpstream: that interface is implemented outside
 * this repo, and widening it broke every existing implementor — the chainId
 * suggest-gate silently degraded when its upstream stopped satisfying the
 * assertion. Optional capabilities are asserted narrowly, never added to the
 * core interface.
 */
export type EvmStateProvenWriter = any;
export type AvailbilityConfidence = number;
export declare const AvailbilityConfidenceBlockHead: AvailbilityConfidence;
export declare const AvailbilityConfidenceFinalized: AvailbilityConfidence;
export type EvmNodeType = string;
export declare const EvmNodeTypeUnknown: EvmNodeType;
export declare const EvmNodeTypeFull: EvmNodeType;
export declare const EvmNodeTypeArchive: EvmNodeType;
export type EvmSyncingState = number;
export declare const EvmSyncingStateUnknown: EvmSyncingState;
export declare const EvmSyncingStateSyncing: EvmSyncingState;
export declare const EvmSyncingStateNotSyncing: EvmSyncingState;
export type EvmStatePoller = any;
/**
 * EvmStatePollerDiagnostics contains diagnostic information about the state poller
 * including block bounds, probe status, and any detection issues.
 */
export interface EvmStatePollerDiagnostics {
    enabled: boolean;
    /**
     * Block head information
     */
    latestBlock: number;
    finalizedBlock: number;
    /**
     * Syncing state
     */
    syncingState: string;
    skipSyncingCheck?: boolean;
    syncingCheckError?: string;
    /**
     * Latest block detection status
     */
    skipLatestBlockCheck?: boolean;
    latestBlockFailureCount?: number;
    latestBlockSuccessfulOnce?: boolean;
    latestBlockDetectionIssue?: string;
    /**
     * Finalized block detection status
     */
    skipFinalizedCheck?: boolean;
    finalizedBlockFailureCount?: number;
    finalizedBlockSuccessfulOnce?: boolean;
    finalizedBlockDetectionIssue?: string;
    /**
     * Earliest block bounds per probe type
     */
    earliestByProbe?: {
        [key: EvmAvailabilityProbeType]: EvmProbeEarliestInfo | undefined;
    };
}
/**
 * EvmProbeEarliestInfo contains information about earliest block detection for a specific probe type
 */
export interface EvmProbeEarliestInfo {
    probeType: EvmAvailabilityProbeType;
    earliestBlock: number;
    schedulerRunning?: boolean;
}
export declare const UpstreamTypeSvm: UpstreamType;
/**
 * SlotSharedVariable mirrors the EVM SharedStateVariable pattern for int64 slot numbers.
 * It lets the state poller publish slot progress to a shared-state backend (memory or Redis)
 * while keeping callers synchronous via the cached local value.
 */
export type SlotSharedVariable = any;
/**
 * SvmUpstream narrows common.Upstream to the surface SVM hooks need to reach
 * into per-upstream state (currently just the state poller). Keeping this a
 * tiny sub-interface avoids committing the full Upstream struct to common/ and
 * parallels the existing EvmUpstream pattern.
 */
export type SvmUpstream = Upstream;
/**
 * SvmStatePoller is the per-upstream slot/health tracker. Concrete type lives in
 * architecture/svm to avoid pulling the full implementation into common.
 */
export type SvmStatePoller = any;
/**
 * MaxShredInsertSlotLagThreshold is the cutoff beyond which an upstream is treated
 * as degraded for shred-insert lag. Solana nodes with high `latest - maxShredInsertSlot`
 * are receiving shreds but not processing them; their reads go stale silently.
 */
export declare const MaxShredInsertSlotLagThreshold: number;
/**
 * SvmChainSolana is the canonical Solana chain identifier. Empty Chain values
 * in SvmNetworkConfig normalize to this constant at NetworkId derivation time
 * so pre-multi-chain configs keep producing "svm:<cluster>" IDs.
 */
export declare const SvmChainSolana = "solana";
/**
 * SvmHistory is the slots from which a cluster's Agave history records block
 * fields. Below them Agave renders the field null whatever an archive holds;
 * a nil bound means the cluster records the field from its first slot.
 */
export interface SvmHistory {
    blocktimefrom?: number;
    blockheightfrom?: number;
}
/**
 * BlockTimeAdaptiveDuration is a duration that is either a fixed value or derived from the
 * network's estimated block time. It's the reusable shape for knobs (e.g. cache
 * TTLs) that should track each chain's cadence rather than a single constant.
 * Wire format accepts a scalar shorthand or an object:
 * 	ttl: 2s                                        # fixed
 * 	ttl: { blockTimeMultiplier: 1 }                # blockTime * 1 (caller default until known)
 * 	ttl: { blockTimeMultiplier: 1, fallback: 2s }  # with explicit cold-start fallback
 * See Resolve for how the value is computed.
 */
export interface BlockTimeAdaptiveDuration {
    /**
     * Fallback is the fixed value. A scalar shorthand sets it directly; in object
     * form it's the cold-start floor used until the block time is known.
     */
    fallback?: Duration;
    /**
     * BlockTimeMultiplier, when > 0, derives the value from the network's
     * estimated block time (blockTime * multiplier).
     */
    blockTimeMultiplier?: number;
}
export type CacheDAL = any;
/**
 * CachePurgeScope describes which cache keys an admin purge should match.
 * Suffix must come from network config (never from API params).
 */
export interface CachePurgeScope {
    networkid: string;
    suffix: string;
    method: string;
    blockref: string;
    dryrun: boolean;
}
/**
 * CachePurgeResult is one connector's outcome from a purge (or dry-run).
 */
export interface CachePurgeResult {
    connectorid: string;
    driver: string;
    matched: number;
    deleted: number;
    durationms: number;
}
/**
 * CachePurger is an optional capability on a CacheDAL. Unsupported
 * implementations must surface an error — never silently no-op.
 */
export type CachePurger = any;
export interface MockCacheDal {
    mock: any;
}
/**
 * Config represents the configuration of the application.
 */
export interface Config {
    logLevel?: LogLevel;
    clusterKey?: string;
    server?: ServerConfig;
    healthCheck?: HealthCheckConfig;
    admin?: AdminConfig;
    database?: DatabaseConfig;
    mesh?: MeshConfig;
    projects?: (ProjectConfig | undefined)[];
    rateLimiters?: RateLimiterConfig;
    metrics?: MetricsConfig;
    proxyPools?: (ProxyPoolConfig | undefined)[];
    tracing?: TracingConfig;
}
export interface ServerConfig {
    listenV4?: boolean;
    httpHostV4?: string;
    listenV6?: boolean;
    httpHostV6?: string;
    httpPort?: number;
    httpPortV4?: number;
    httpPortV6?: number;
    grpcEnabled?: boolean;
    grpcHostV4?: string;
    grpcPortV4?: number;
    grpcHostV6?: string;
    grpcPortV6?: number;
    grpcMaxRecvMsgSize?: number;
    grpcMaxSendMsgSize?: number;
    grpcReflection?: boolean;
    maxTimeout?: Duration;
    readTimeout?: Duration;
    writeTimeout?: Duration;
    enableGzip?: boolean;
    tls?: TLSConfig;
    aliasing?: AliasingConfig;
    waitBeforeShutdown?: Duration;
    waitAfterShutdown?: Duration;
    includeErrorDetails?: boolean;
    trustedIPForwarders?: string[];
    trustedIPHeaders?: string[];
    responseHeaders?: {
        [key: string]: string;
    };
    /**
     * MaxRequestBodySize caps one HTTP request body in bytes, counted after
     * gzip decompression (0 = unlimited). An over-limit body gets HTTP 413
     * and none of it runs.
     */
    maxRequestBodySize?: number;
    webSocket?: WebSocketServerConfig;
    /**
     * ExecutionHeaders controls the per-request diagnostic headers
     * (X-ERPC-Attempts, X-ERPC-Upstreams-Tried, etc.) that expose how
     * eRPC routed and resolved each request. Defaults to "all" — set
     * "summary" to keep only counters, or "off" to disable entirely
     * (useful for low-latency / bandwidth-constrained clients).
     */
    executionHeaders?: ExecutionHeadersMode;
    /**
     * CostHeaders opts into the cost/billing response headers
     * (X-ERPC-Calls, X-ERPC-Billable, X-ERPC-Methods, X-ERPC-Credits,
     * X-ERPC-Credits-Version) on single and batch responses. Off by
     * default. Credit-unit pricing is vendor-level configuration — see
     * CreditUnitsProvider and UpstreamConfig.CreditUnits.
     */
    costHeaders?: boolean;
}
export interface WebSocketServerConfig {
    /**
     * Enabled accepts WebSocket upgrades on the HTTP port. Off by default:
     * with it off an upgrade request is ordinary HTTP.
     */
    enabled?: boolean;
    readBufferSize?: number;
    writeBufferSize?: number;
    maxMessageSize?: number;
    pingInterval?: Duration;
    maxSubscriptionsPerConnection?: number;
    /**
     * MaxConcurrentRequestsPerConnection bounds the messages a connection has
     * in flight; further frames wait (backpressure) instead of being rejected.
     * A batch is one message; its requests run concurrently, as over HTTP.
     */
    maxConcurrentRequestsPerConnection?: number;
    /**
     * MaxConnections caps concurrent client connections on this instance
     * (0 = unlimited). Unlike the per-IP cap it holds when client IPs are
     * unknown or spoofed.
     */
    maxConnections?: number;
    /**
     * MaxConnectionsPerIP caps concurrent client connections from one
     * resolved client IP (0 = unlimited); see trustedIPForwarders.
     */
    maxConnectionsPerIP?: number;
    /**
     * MaxSubscriptions caps active subscriptions across all connections on
     * this instance (0 = unlimited).
     */
    maxSubscriptions?: number;
}
/**
 * ExecutionHeadersMode controls how much per-request execution detail is
 * exposed in HTTP response headers.
 */
export type ExecutionHeadersMode = string;
/**
 * ExecutionHeadersAll emits the full set: counters + per-upstream
 * trace (upstream IDs, outcomes, reasons, durations). Default.
 */
export declare const ExecutionHeadersAll: ExecutionHeadersMode;
/**
 * ExecutionHeadersSummary emits only the counter triplet
 * (X-ERPC-Attempts/Retries/Hedges) + the cache-hit / final-upstream
 * markers. Skips the (potentially large) per-attempt slice headers.
 */
export declare const ExecutionHeadersSummary: ExecutionHeadersMode;
/**
 * ExecutionHeadersOff disables all X-ERPC-* diagnostic headers.
 */
export declare const ExecutionHeadersOff: ExecutionHeadersMode;
export interface HealthCheckConfig {
    mode?: HealthCheckMode;
    auth?: AuthConfig;
    defaultEval?: string;
}
export type HealthCheckMode = string;
export declare const HealthCheckModeSimple: HealthCheckMode;
export declare const HealthCheckModeNetworks: HealthCheckMode;
export declare const HealthCheckModeVerbose: HealthCheckMode;
export declare const EvalAnyInitializedUpstreams = "any:initializedUpstreams";
export declare const EvalAnyErrorRateBelow90 = "any:errorRateBelow90";
export declare const EvalAllErrorRateBelow90 = "all:errorRateBelow90";
export declare const EvalAnyErrorRateBelow100 = "any:errorRateBelow100";
export declare const EvalAllErrorRateBelow100 = "all:errorRateBelow100";
export declare const EvalEvmAnyChainId = "any:evm:eth_chainId";
export declare const EvalEvmAllChainId = "all:evm:eth_chainId";
export declare const EvalAllActiveUpstreams = "all:activeUpstreams";
export type TracingProtocol = string;
export declare const TracingProtocolHttp: TracingProtocol;
export declare const TracingProtocolGrpc: TracingProtocol;
export interface TracingConfig {
    enabled?: boolean;
    endpoint?: string;
    protocol?: TracingProtocol;
    sampleRate?: number;
    detailed?: boolean;
    serviceName?: string;
    headers?: {
        [key: string]: string;
    };
    tls?: TLSConfig;
    resourceAttributes?: {
        [key: string]: string;
    };
    /**
     * ForceTraceMatchers defines conditions for force-tracing requests.
     * Each matcher can specify network and/or method patterns.
     * Multiple patterns can be separated by "|" (OR within field).
     * Both network and method must match if both are specified (AND between fields).
     * If only one field is specified, only that field is checked.
     */
    forceTraceMatchers?: (ForceTraceMatcher | undefined)[];
}
/**
 * ForceTraceMatcher defines a condition for force-tracing requests.
 */
export interface ForceTraceMatcher {
    /**
     * Network patterns to match (e.g., "evm:1", "evm:1|evm:42161", "evm:*")
     * Multiple patterns separated by "|" act as OR conditions.
     */
    network?: string;
    /**
     * Method patterns to match (e.g., "eth_call", "debug_*|trace_*")
     * Multiple patterns separated by "|" act as OR conditions.
     */
    method?: string;
}
export interface AdminConfig {
    auth?: AuthConfig;
    cors?: CORSConfig;
    allowMethods?: string[];
    denyMethods?: string[];
}
export interface AliasingConfig {
    rules: (AliasingRuleConfig | undefined)[];
}
export interface AliasingRuleConfig {
    matchDomain: string;
    serveProject: string;
    serveArchitecture: string;
    serveChain: string;
}
export interface DatabaseConfig {
    evmJsonRpcCache?: CacheConfig;
    svmJsonRpcCache?: CacheConfig;
    sharedState?: SharedStateConfig;
}
export interface SharedStateConfig {
    /**
     * ClusterKey identifies the logical group for shared counters across replicas (multi-tenant friendly)
     */
    clusterKey?: string;
    /**
     * Connector contains the storage driver configuration (redis, postgresql, dynamodb, memory)
     */
    connector?: ConnectorConfig;
    /**
     * FallbackTimeout is the timeout for remote storage operations (lock/get/set/publish).
     * It is a seconds-scale network timeout and NOT a foreground latency budget.
     */
    fallbackTimeout?: Duration;
    /**
     * LockTtl is the expiration for the distributed lock key in the backing store.
     * Should comfortably exceed the expected duration of remote writes.
     */
    lockTtl?: Duration;
    /**
     * LockMaxWait caps how long a background counter push waits for a lock another
     * instance holds (retrying every lockRetryInterval) before it relies on its publish.
     */
    lockMaxWait?: Duration;
    /**
     * UpdateMaxWait caps how long the foreground path will spend computing a new value
     * (e.g., polling latest block) before returning the current local value.
     */
    updateMaxWait?: Duration;
    /**
     * HeadMesh enables regional Redis head sharing and single-leader polling across
     * replicas so N pods share 1 upstream latest-block poll per interval.
     */
    headMesh?: HeadMeshConfig;
}
export interface HeadMeshConfig {
    /**
     * Enabled turns on shared EVM latest-header pub/sub and single-pod poller leases.
     * Defaults to false so deployments opt in explicitly.
     */
    enabled?: boolean;
    /**
     * KeyPrefix overrides the Redis namespace prefix for head mesh keys and pub/sub
     * channels (defaults to sharedState.clusterKey). Setting a shared regional prefix
     * lets co-located deployments (e.g. Edge + Internal) share polled headers for
     * identical upstream endpoints.
     */
    keyPrefix?: string;
    /**
     * LeaseTtl is the TTL of the single-pod leader lease per upstream key.
     * Defaults to 15s (minimum 2s).
     */
    leaseTtl?: Duration;
    /**
     * FallbackAfter is the maximum staleness past an upstream's expected poll pace
     * before a follower automatically falls back to local HTTP polling.
     * Defaults to 2s (minimum 500ms).
     */
    fallbackAfter?: Duration;
    /**
     * FollowerOnly disables leader election and publishing on this deployment so
     * pods only consume peer-published headers, falling back to local polling when
     * no fresh shared header arrives within FallbackAfter.
     */
    followerOnly?: boolean;
    /**
     * ObserveOnly enables shadow sampling: pods receive, validate, and count
     * peer updates (shadow_follower_skip) without skipping local upstream polls.
     */
    observeOnly?: boolean;
    /**
     * Per-pipeline enable gates (nil defaults to HeadMeshConfig.IsEnabled()).
     */
    evmLatest?: boolean;
    evmFinalized?: boolean;
    svmSlots?: boolean;
    /**
     * Optional per-pipeline observe-only shadow overrides (nil falls back to ObserveOnly).
     */
    evmFinalizedObserveOnly?: boolean;
    svmSlotsObserveOnly?: boolean;
}
/**
 * CachingStrategy controls write-side admission when combined with a response
 * cacheability mark (see AllowsCacheWrite). Cache hits are served with zero
 * re-validation, so modules that decide grades (consensus in v1) mark the
 * response instead of teaching the cache policy names.
 */
export type CachingStrategy = string;
export declare const CachingStrategyDefaultAllow: CachingStrategy;
export declare const CachingStrategyDefaultIgnore: CachingStrategy;
export interface CacheConfig {
    connectors?: TsConnectorConfig[];
    policies?: (CachePolicyConfig | undefined)[];
    compression?: CompressionConfig;
    /**
     * CachingStrategy is the default write posture for unmarked responses.
     * Omit → defaultAllow (today's open write). defaultIgnore writes only when
     * a module marks the response cacheable (true).
     */
    cachingStrategy?: 'defaultAllow' | 'defaultIgnore';
}
export interface CompressionConfig {
    enabled?: boolean;
    algorithm?: string;
    zstdLevel?: string;
    threshold?: number;
}
export interface CacheMethodConfig {
    reqRefs: any[][];
    respRefs: any[][];
    finalized: boolean;
    realtime: boolean;
    stateful?: boolean;
    /**
     * TranslateLatestTag controls whether the method-level tag translation should convert "latest" to a concrete hex block number.
     * When nil or true, translation is enabled by default.
     */
    translateLatestTag?: boolean;
    /**
     * TranslateFinalizedTag controls whether the method-level tag translation should convert "finalized" to a concrete hex block number.
     * When nil or true, translation is enabled by default.
     */
    translateFinalizedTag?: boolean;
    /**
     * EnforceBlockAvailability controls whether per-upstream block availability bounds (upper/lower)
     * are enforced for this method at the network level. When nil or true, enforcement is enabled.
     */
    enforceBlockAvailability?: boolean;
}
export interface CachePolicyConfig {
    connector: string;
    network?: string;
    method?: string;
    params?: any[];
    finality?: DataFinalityState;
    empty?: CacheEmptyBehavior;
    appliesTo?: 'get' | 'set' | 'both';
    minItemSize?: ByteSize;
    maxItemSize?: ByteSize;
    /**
     * TTL is either a fixed duration ("2s") or, in object form, derived from the
     * network's estimated block time ({ blockTimeMultiplier: 1, fallback: 2s }).
     * For realtime finality the resolved value is the age limit; the fixed/
     * fallback component is also used as the cache storage expiry. See
     * BlockTimeAdaptiveDuration.
     */
    ttl?: Duration | BlockTimeAdaptiveDuration;
}
export type ConnectorDriverType = string;
export declare const DriverMemory: ConnectorDriverType;
export declare const DriverRedis: ConnectorDriverType;
export declare const DriverPostgreSQL: ConnectorDriverType;
export declare const DriverDynamoDB: ConnectorDriverType;
export declare const DriverGrpc: ConnectorDriverType;
export interface ConnectorConfig {
    id?: string;
    driver: TsConnectorDriverType;
    /**
     * Tags label the data source a connector caches, so the `use-upstream`
     * directive can gate which connector is read/written — e.g. a connector
     * fed by a system-transaction node tagged `systx` is only used when the
     * request's selector admits it. Same glob/`!negation` grammar as upstream
     * tags. Untagged connectors are always eligible (a use-upstream pin meant
     * for upstreams must not disable a normal cache).
     */
    tags?: string[];
    memory?: MemoryConnectorConfig;
    redis?: RedisConnectorConfig;
    dynamodb?: DynamoDBConnectorConfig;
    postgresql?: PostgreSQLConnectorConfig;
    grpc?: GrpcConnectorConfig;
    failsafeForGets?: (FailsafeConfig | undefined)[];
    failsafeForSets?: (FailsafeConfig | undefined)[];
}
export interface GrpcConnectorConfig {
    bootstrap?: string;
    servers?: string[];
    headers?: {
        [key: string]: string;
    };
    getTimeout?: Duration;
    /**
     * NetworkId pins every server in this connector to one network and skips
     * the eth_chainId bootstrap probe.
     * Required for SVM. Solana has no numeric chain id — cluster identity is
     * the genesis hash — and eth_chainId returns Unimplemented, so the probe
     * fails and no client is ever registered. Probing GetGenesisHash instead
     * is not an option either: the BDS reader deliberately does not publish
     * one until it can verify its own, so identity here has to be asserted by
     * configuration rather than discovered.
     * Leave unset for EVM to keep the probe, which also arms the per-request
     * chain-identity assertion that catches an endpoint cross-wired LATER — a
     * static binding cannot.
     */
    networkId?: string;
    /**
     * PoolSize is the number of independent gRPC connections opened to each
     * backing server, selected round-robin per request. Larger values raise the
     * concurrent-stream ceiling and shrink the blast radius of a single wedged
     * connection, at the cost of more open connections per server. When unset
     * (0) a built-in default is used.
     */
    poolSize?: number;
    /**
     * HealthCheckService is a grpc.health.v1 service name. When set, each
     * connection watches it on every resolved address and sends requests only
     * to addresses reporting SERVING. Empty (default) disables health checking.
     */
    healthCheckService?: string;
    /**
     * ForwardUserId attaches the request's resolved user id as outgoing
     * x-erpc-user-id gRPC metadata on every call (unary, streaming, and cache
     * reads), unless grpc.headers pins that key. The id comes from whichever
     * auth strategy resolved the caller (client IP or CIDR under network auth,
     * wallet address under siwe, JWT sub, database user id, secret id) or from
     * trustUserIdHeader. Enable only for trusted internal BDS backends; default
     * false prevents leaking caller identities to third-party providers.
     */
    forwardUserId?: boolean;
    /**
     * GetHeaders are optional gRPC metadata key/value pairs attached only on
     * cache Get() calls — never on bootstrap eth_chainId probes or background
     * head polls (earliest/latest/finalized). Use for per-read hints (such as
     * memory-only read tiers or cache routing tags) that must not affect chain
     * discovery or head tracking. Keys must be lowercase per gRPC metadata
     * rules; keys pinned in grpc.headers take precedence on collision.
     */
    getHeaders?: {
        [key: string]: string;
    };
}
export interface MemoryConnectorConfig {
    maxItems: number;
    maxTotalSize: string;
    emitMetrics?: boolean;
}
export interface MockConnectorConfig {
    memoryconnectorconfig: MemoryConnectorConfig;
    getdelay: number;
    setdelay: number;
    geterrorrate: number;
    seterrorrate: number;
}
export interface TLSConfig {
    enabled: boolean;
    certFile: string;
    keyFile: string;
    caFile?: string;
    insecureSkipVerify?: boolean;
}
export interface RedisConnectorConfig {
    addr?: string;
    username?: string;
    db?: number;
    tls?: TLSConfig;
    connPoolSize?: number;
    uri: string;
    initTimeout?: Duration;
    getTimeout?: Duration;
    setTimeout?: Duration;
    lockRetryInterval?: Duration;
    iamAuth?: RedisIAMAuthConfig;
}
export interface DynamoDBConnectorConfig {
    table?: string;
    region?: string;
    endpoint?: string;
    auth?: AwsAuthConfig;
    partitionKeyName?: string;
    rangeKeyName?: string;
    reverseIndexName?: string;
    ttlAttributeName?: string;
    initTimeout?: Duration;
    getTimeout?: Duration;
    setTimeout?: Duration;
    maxRetries?: number;
    statePollInterval?: Duration;
    lockRetryInterval?: Duration;
}
export interface PostgreSQLConnectorConfig {
    connectionUri: string;
    table: string;
    minConns?: number;
    maxConns?: number;
    initTimeout?: Duration;
    getTimeout?: Duration;
    setTimeout?: Duration;
    iamAuth?: PostgreSQLIAMAuthConfig;
    /**
     * SkipSchemaSetup skips all startup DDL (CREATE TABLE/INDEX, column
     * migrations, pg_cron) and the local expired-row cleanup DELETE loop. Set
     * it for connectors whose ConnectionUri targets a read-only replica (e.g.
     * an Aurora global-database secondary): DDL cannot execute there (SQLSTATE
     * 25006) and is not write-forwarded, so the writer-region connector owns
     * the schema and the replica receives it via storage replication.
     */
    skipSchemaSetup?: boolean;
}
export interface AwsAuthConfig {
    mode: 'file' | 'env' | 'secret';
    credentialsFile: string;
    profile: string;
    accessKeyID: string;
    secretAccessKey: string;
}
/**
 * RedisIAMAuthConfig enables AWS IAM authentication for ElastiCache (Valkey ≥7.2
 * or Redis OSS ≥7.0). When enabled, eRPC mints SigV4-presigned auth tokens via
 * go-redis's CredentialsProviderContext on every new connection. TLS is required
 * (auto-enabled by SetDefaults). For IAM-enabled ElastiCache users, the user
 * name and user ID must be identical — supply that single value as UserID.
 */
export interface RedisIAMAuthConfig {
    enabled: boolean;
    /**
     * CacheName is the ElastiCache replication-group ID.
     * Will be lowercased automatically (AWS lowercases cache names at creation time).
     */
    cacheName: string;
    /**
     * Region is optional — derived from AWS_REGION / instance metadata when omitted.
     */
    region?: string;
    userID: string;
    /**
     * Auth selects the AWS credential source (same shape as DynamoDB's auth).
     * Omit to use the default credential chain (instance role, env vars, …).
     */
    auth?: AwsAuthConfig;
}
/**
 * PostgreSQLIAMAuthConfig enables AWS IAM authentication for RDS PostgreSQL.
 * eRPC mints SigV4-presigned tokens via pgxpool.BeforeConnect on each new pool
 * connection. SSL is required (auto-enforced via sslmode=require by SetDefaults).
 */
export interface PostgreSQLIAMAuthConfig {
    enabled: boolean;
    /**
     * Endpoint is host:port of the RDS instance. If empty, derived from
     * ConnectionUri at SetDefaults time.
     */
    endpoint?: string;
    /**
     * Region is optional — derived from AWS_REGION / instance metadata when omitted.
     */
    region?: string;
    /**
     * DBUser is the database user mapped to the IAM role (must be granted rds_iam
     * in PostgreSQL). If empty, derived from the user in ConnectionUri.
     */
    dbUser?: string;
    auth?: AwsAuthConfig;
}
export interface ProjectConfig {
    id: string;
    auth?: AuthConfig;
    cors?: CORSConfig;
    providers?: (ProviderConfig | undefined)[];
    upstreamDefaults?: UpstreamConfig;
    upstreams?: (UpstreamConfig | undefined)[];
    networkDefaults?: NetworkDefaults;
    networks?: (NetworkConfig | undefined)[];
    rateLimitBudget?: string;
    /**
     * Configure user agent tracking at the project level
     */
    userAgentMode?: UserAgentTrackingMode;
    /**
     * TrustUserIdHeader makes erpc read the caller's user identity from
     * X-ERPC-User-Id (see common.HeaderUserId) and optional rate-limit budget ID
     * from X-ERPC-Rate-Limit-Budget (see common.HeaderRateLimitBudget) — but only
     * when no auth strategy resolved a user (auth wins). This is for deployments
     * that authenticate callers in front of erpc (e.g. an API gateway) and want
     * per-user telemetry and budget-scoped request policies (such as
     * getLogsMaxAllowedRange) without erpc performing auth itself. Setting the
     * budget via header does not enable eRPC auth rate limiting unless an auth
     * strategy is configured, and never grants strategy capabilities such as
     * allowClientDirectives. erpc does NOT validate these headers, so enable this
     * ONLY when erpc is reachable solely by a trusted proxy that sets them and
     * strips any client copy. Default false.
     */
    trustUserIdHeader?: boolean;
    forwardHeaders?: string[];
    allowClientDirectives?: string;
    ignoreMethods?: string[];
    allowMethods?: string[];
    /**
     * Integrity is the project-wide data-integrity configuration. It applies to
     * all networks; each network may override it with its own integrity block.
     */
    integrity?: IntegrityConfig;
    /**
     * ScoreMetricsWindowSize is the tumbling window the per-upstream
     * health tracker uses for its rolling counters (errorRate, p50/p70/
     * p95 latency, throttledRate, misbehaviorRate). At each tick the
     * counters reset and start re-accumulating, so this knob effectively
     * controls how fast a degraded upstream's metrics start reflecting
     * the new reality. Short windows (e.g. 30s) react quickly but give
     * noisier ranking; long windows (5–10m) give stable averages but
     * hide spikes for longer. Defaults to 10m when zero — production
     * systems typically leave it default; the eRPC simulator overrides
     * to 30s so knob changes show up in the UI within seconds.
     */
    scoreMetricsWindowSize?: Duration;
}
/**
 * LegacyProjectFields collects the deprecated project-level scoring +
 * routing keys. The translator inspects these to synthesize a
 * `selectionPolicy.eval` for each network and to emit deprecation
 * warnings. All fields are zero-valued for a clean modern config.
 * `scoreMetricsWindowSize` was previously listed here as inert; it is
 * now a first-class field on ProjectConfig (above) — operators
 * control the health tracker window directly.
 */
export interface LegacyProjectFields {
    routingStrategy?: string;
    scoreGranularity?: string;
    scorePenaltyDecayRate?: number;
    scoreSwitchHysteresis?: number;
    scoreMinSwitchInterval?: Duration;
    scoreMetricsMode?: string;
    scoreRefreshInterval?: Duration;
}
/**
 * UserAgentTrackingMode controls how user agents are recorded for metrics/labels
 */
export type UserAgentTrackingMode = string;
/**
 * UserAgentTrackingModeSimplified lowers cardinality by bucketing common user agents
 */
export declare const UserAgentTrackingModeSimplified: UserAgentTrackingMode;
/**
 * UserAgentTrackingModeRaw records the user agent string as-is (high cardinality)
 */
export declare const UserAgentTrackingModeRaw: UserAgentTrackingMode;
export interface NetworkDefaults {
    rateLimitBudget?: string;
    failsafe?: (FailsafeConfig | undefined)[];
    selectionPolicy?: SelectionPolicyConfig;
    directiveDefaults?: DirectiveDefaultsConfig;
    evm?: TsEvmNetworkConfigForDefaults;
    svm?: TsSvmNetworkConfigForDefaults;
    multiplexing?: boolean;
    cacheKeySuffix?: string;
    failover?: FailoverConfig;
    maxClientBatchSize?: number;
    /**
     * MaxResponseBytes caps one upstream JSON-RPC response body in bytes,
     * counted after gzip decompression (0 or unset = unlimited). Reading
     * aborts as soon as the limit is crossed.
     */
    maxResponseBytes?: number;
}
/**
 * FailoverConfig controls per-request escalation to fallback-tier upstreams,
 * independent of the selection policy.
 */
export interface FailoverConfig {
    /**
     * OnDefaultsExhausted tries upstreams not tagged `tier:fallback` first and
     * advances to the fallback tier within the same request only once every
     * other upstream failed with an error retryable toward the network.
     * Defaults to true when omitted (no-op if no upstream is tagged
     * `tier:fallback`); set to false to disable per-request fallback escape.
     */
    onDefaultsExhausted?: boolean;
}
export interface CORSConfig {
    allowedOrigins: string[];
    allowedMethods: string[];
    allowedHeaders: string[];
    exposedHeaders: string[];
    allowCredentials?: boolean;
    maxAge: number;
}
export type VendorSettings = {
    [key: string]: any;
};
export interface ProviderConfig {
    id?: string;
    vendor: string;
    settings?: VendorSettings;
    onlyNetworks?: string[];
    ignoreNetworks?: string[];
    upstreamIdTemplate?: string;
    overrides?: {
        [key: string]: UpstreamConfig | undefined;
    };
}
/**
 * TagTierFallback marks an upstream as part of the fallback tier, used only
 * when the other upstreams are unavailable.
 */
export declare const TagTierFallback = "tier:fallback";
/**
 * RateLimitCountMode selects the accounting unit an upstream's rate-limit
 * budget charges per call.
 */
export type RateLimitCountMode = string;
/**
 * RateLimitCountModeRequest (default) charges a flat 1 hit per call,
 * regardless of method — the historical eRPC behavior.
 */
export declare const RateLimitCountModeRequest: RateLimitCountMode;
/**
 * RateLimitCountModeCredit charges the request's resolved vendor
 * credit-unit cost (the same table used for cost accounting), so a
 * heavy eth_getLogs consumes more budget than a cheap eth_blockNumber.
 * The pre-flight table estimate is used (the real cost is not known
 * until after the call); a 0-CU method consumes nothing.
 */
export declare const RateLimitCountModeCredit: RateLimitCountMode;
export interface UpstreamConfig {
    id?: string;
    type?: TsUpstreamType;
    /**
     * Tags is the single canonical user-applied label set. Convention is
     * `<dimension>:<value>` so a single upstream can carry orthogonal labels:
     *   tags:
     *     - tier:main               # used by .preferTag for tiering
     *     - region:us-east          # used by .spreadAcrossTags('region:')
     *     - sequencer:op-base       # shared-fate label
     * Bare strings (no prefix) work too. Patterns supported by every
     * stdlib tag method: glob (`*`, `?`) and `!negation`.
     * Tier convention: `tier:fallback` declares a fallback-tier upstream
     * (matches the long-standing eRPC convention; the default policy
     * looks for `!tier:fallback` as the primary tier).
     * The legacy `group: X` / `cohort: Y` YAML keys are accepted at
     * load time only — UnmarshalYAML rewrites them as `tier:X` /
     * `cohort:Y` tags and forgets them. There is no Go-level Group or
     * Cohort field; programmatic code uses Tags directly.
     */
    tags?: string[];
    vendorName?: string;
    endpoint?: string;
    evm?: EvmUpstreamConfig;
    svm?: SvmUpstreamConfig;
    jsonRpc?: JsonRpcUpstreamConfig;
    grpc?: GrpcUpstreamConfig;
    ignoreMethods?: string[];
    allowMethods?: string[];
    autoIgnoreUnsupportedMethods?: boolean;
    failsafe?: (FailsafeConfig | undefined)[];
    rateLimitBudget?: string;
    rateLimitAutoTune?: RateLimitAutoTuneConfig;
    /**
     * RateLimitCountMode selects how this upstream's rate-limit budget
     * counts a call: "request" (default) charges 1 hit, "credit" charges the
     * request's resolved vendor credit-unit cost. Empty resolves to
     * "request". Applies to the upstream-level budget only.
     */
    rateLimitCountMode?: RateLimitCountMode;
    /**
     * CreditUnits overrides the vendor's built-in per-method credit table
     * (CreditUnitsProvider) for this upstream, merged per method over the
     * vendor defaults ("*" = fallback for unlisted methods). Normally set
     * once per provider via `providers[].settings.creditUnits`, which is
     * copied onto every upstream the provider generates.
     */
    creditUnits?: {
        [key: string]: number;
    };
    /**
     * CreditAllowance is the prepaid credit allowance of the vendor account
     * this upstream bills to. When set and the vendor reports account usage
     * (common.CreditUsageProvider), the selection policy sees `u.creditPace`:
     * credits used this billing period over the allowance pro-rated to when
     * the vendor's count is complete (common.CreditUsage.CountedThrough).
     */
    creditAllowance?: CreditAllowanceConfig;
    shadow?: ShadowUpstreamConfig;
    /**
     * Routing holds per-upstream routing hints consumed by the selection
     * policy. `scoreMultipliers` bias this upstream's rank inside
     * `sortByScore` (see SelectionPolicyConfig): the engine resolves the
     * matching entry for each (network, method, finality) tick and exposes
     * the resulting weight map to the eval function as `u.scoreMultipliers`.
     * When the upstream omits its own `routing` block, `ApplyDefaults`
     * inherits the project-level `upstreamDefaults.routing` (all-or-nothing,
     * matching the Tags inheritance pattern).
     */
    routing?: UpstreamRoutingConfig;
}
/**
 * UpstreamRoutingConfig holds per-upstream routing hints. Today this is
 * the home of `scoreMultipliers` (per-upstream weight overrides folded
 * into `sortByScore`) and `probe` (per-upstream opt-out for the
 * selection policy's `probeExcluded` shadow-mirror traffic).
 */
export interface UpstreamRoutingConfig {
    /**
     * ScoreMultipliers biases this upstream's rank. Each entry is a
     * matcher (network/method/finality) plus weight overrides; the engine
     * resolves the first matching entry per tick and hands it to the eval
     * function as `u.scoreMultipliers`. `sortByScore` merges it over the
     * base weights by default (see its `multipliers` option).
     */
    scoreMultipliers?: (ScoreMultiplierConfig | undefined)[];
    /**
     * ScoreLatencyQuantile selects which response-time quantile feeds the
     * score (e.g. 0.9 → p90). When unset, the policy's own
     * `sortByScore({ latencyQuantile })` (default p70) applies.
     */
    scoreLatencyQuantile?: number;
    /**
     * Probe gates whether the selection policy's `probeExcluded` step
     * may shadow-mirror real requests to THIS upstream when it's
     * currently in the excluded set. `"on"` (default) opts in; `"off"`
     * disables probing entirely — the upstream stays excluded
     * permanently once predicates trip until an operator intervenes
     * (manual cordon/uncordon, or until the predicate stops matching
     * via state-poller-driven structural metrics like head lag). Use
     * `"off"` for pay-per-call vendors where shadow traffic eats quota.
     */
    probe?: ProbeMode | "on" | "off";
}
/**
 * ProbeMode is the per-upstream `routing.probe` enum.
 */
export type ProbeMode = string;
/**
 * ProbeModeOn — default. The selection policy may mirror sampled
 * real requests to this upstream while it's excluded so it
 * accumulates fresh tracker samples for natural re-admission.
 */
export declare const ProbeModeOn: ProbeMode;
/**
 * ProbeModeOff — never mirror. Upstream stays excluded after
 * predicates trip; only structural signals (head lag, etc.) can
 * drive re-admission.
 */
export declare const ProbeModeOff: ProbeMode;
/**
 * ScoreMultiplierConfig is one per-upstream weight override. The matcher
 * fields (network/method/finality) scope the entry — leave them empty (or
 * `"*"`) for an entry that applies to every request. Weight fields are
 * pointers so "unset" is distinct from "zero": an unset weight inherits
 * from the policy's base weights (merge mode), a zero weight removes that
 * metric's contribution. `overall` scales the upstream's FINAL score — a
 * preference dial where >1 prefers this upstream and <1 avoids it.
 */
export interface ScoreMultiplierConfig {
    network?: string;
    method?: string;
    finality?: DataFinalityState[];
    overall?: number;
    errorRate?: number;
    respLatency?: number;
    throttledRate?: number;
    blockHeadLag?: number;
    finalizationLag?: number;
    misbehaviors?: number;
    /**
     * TotalRequests is accepted for backward compatibility but no longer
     * influences scoring (the score is computed from rolling-window rates,
     * not absolute request counts).
     */
    totalRequests?: number;
}
export interface ShadowUpstreamConfig {
    enabled: boolean;
    sampleRate?: number;
    ignoreFields?: {
        [key: string]: string[];
    };
    /**
     * PinBlockTag rewrites a "latest" block selector (stated or omitted) of a state read in the
     * mirrored copy to the block the primary was sent: its response's own block number when it
     * carries one, else the request's Latest, or the serving upstream's own head when the tag
     * reached it as is. Without it the shadow executes the tag at its OWN head wall-clock-later
     * than the primary did, so any read of volatile state (pool reserves, oracle prices — most
     * visibly large multicalls) diverges by construction and reports a mismatch that says nothing
     * about correctness. Default false: the shadow is sent the primary's params as they are.
     */
    pinBlockTag?: boolean;
    /**
     * TxBroadcasts also sends this shadow each transaction broadcast (EVM eth_sendRawTransaction,
     * Solana sendTransaction / sendRawTransaction) the client made once the primary returned a
     * successful result (no primary error and no JSON-RPC error) and the shadow matches any
     * explicit UseUpstream selector on the request, with the shadow's answer never reaching the
     * client. It suits a destination whose acceptance proves nothing, such as a block builder
     * that acknowledges transactions it can never include: joined to the network, it would answer
     * first and hide every real rejection.
     * Default false: broadcasts are never mirrored.
     */
    txBroadcasts?: boolean;
}
/**
 * Deprecated: UpstreamIntegrityConfig is a non-functional legacy stub (never
 * read at runtime). Configure data integrity via the network `integrity` block.
 * Retained only so existing YAML still parses.
 */
export interface UpstreamIntegrityConfig {
    eth_getBlockReceipts?: UpstreamIntegrityEthGetBlockReceiptsConfig;
}
export interface UpstreamIntegrityEthGetBlockReceiptsConfig {
    enabled?: boolean;
    checkLogIndexStrictIncrements?: boolean;
    checkLogsBloom?: boolean;
}
export type UJAlias = UpstreamConfig;
export type UYAlias = UpstreamConfig;
/**
 * CreditAllowanceConfig is a vendor account's prepaid credit allowance per
 * billing period. ApiKey is the account's admin key; the vendor uses it to
 * read account-wide usage, calls from outside eRPC included.
 */
export interface CreditAllowanceConfig {
    credits: number;
    apiKey: string;
}
export interface RateLimitAutoTuneConfig {
    enabled?: boolean;
    adjustmentPeriod: Duration;
    errorRateThreshold: number;
    increaseFactor: number;
    decreaseFactor: number;
    minBudget: number;
    maxBudget: number;
}
export interface JsonRpcUpstreamConfig {
    supportsBatch?: boolean;
    batchMaxSize?: number;
    batchMaxWait?: Duration;
    enableGzip?: boolean;
    headers?: {
        [key: string]: string;
    };
    proxyPool?: string;
}
/**
 * GrpcUpstreamConfig tunes a gRPC (grpc:// / grpc+bds:// / grpcs://) upstream. It is the
 * gRPC analogue of JsonRpcUpstreamConfig: JsonRpc holds JSON-RPC/HTTP-specific
 * knobs, this holds gRPC-specific ones. Headers are applied as gRPC metadata on
 * every outbound request (e.g. an edge-api auth key: authorization: Bearer ...).
 */
export interface GrpcUpstreamConfig {
    headers?: {
        [key: string]: string;
    };
    /**
     * PoolSize is the number of independent gRPC connections opened to this
     * upstream, selected round-robin per request. See GrpcConnectorConfig.PoolSize.
     * When unset (0) a built-in default is used.
     */
    poolSize?: number;
    /**
     * HealthCheckService: see GrpcConnectorConfig.HealthCheckService.
     */
    healthCheckService?: string;
    /**
     * ForwardUserId: see GrpcConnectorConfig.ForwardUserId.
     */
    forwardUserId?: boolean;
}
/**
 * EvmRequestFormat names the request form an upstream's client parses
 * correctly. It applies to the state and block overrides and the call
 * objects of the methods eRPC knows the shape of (architecture/evm
 * request_format.go); every other method and every value eRPC cannot read
 * exactly is sent unchanged.
 */
export type EvmRequestFormat = string;
/**
 * EvmRequestFormatCanonical sends storage keys and values in state
 * overrides as 32-byte hex words: the execution-apis spec, geth and reth.
 */
export declare const EvmRequestFormatCanonical: EvmRequestFormat;
/**
 * EvmRequestFormatErigonLegacy sends the form Erigon up to v2.60.5 parses:
 * minimal storage values, "data" for trace_call's "input", and Erigon's
 * blockOverride field names for eth_callMany. A request whose meaning
 * Erigon would silently drop (a state-override or blockOverride field it
 * does not know, unequal "input" and "data") is not sent to the upstream,
 * so another upstream answers it.
 */
export declare const EvmRequestFormatErigonLegacy: EvmRequestFormat;
export interface EvmUpstreamConfig {
    chainId: number;
    statePollerInterval?: Duration;
    /**
     * StatePollerDebounce overrides the debounce interval for the state poller.
     * When 0 (default), the interval is dynamically inferred from the chain's
     * observed block time; until that is known, the network-level
     * FallbackStatePollerDebounce when set, else 0.7s (the 1s cold block
     * time × dynamicBlockTimeDebounceMultiplier).
     */
    statePollerDebounce?: Duration;
    /**
     * FinalizedPollerDebounce sets a minimum spacing (floor) between finalized
     * block polls for this upstream, for chains whose finality takes minutes. The
     * floor is min(finalizedPollerDebounce, a third of the chain time from the
     * upstream's finalized block to the network head), so a stored finalized block
     * is polled again once it is half as old as the chain's own finality delay: a
     * fast-finality chain stays fresh under any value. While the head or the
     * finalized block is unknown there is no floor. Precedence depends on the
     * path:
     *   - Periodic polls (PollFinalizedBlockNumber): max(regular finalized debounce,
     *     floor, head backoff while benched and idle), so a longer
     *     statePollerDebounce, finalizedDebounceDepthMultiplier-derived debounce, or
     *     head backoff still wins.
     *   - On-demand finalized refreshes (RefreshFinalized with maxAge <= 0):
     *     max(pollCadence, floor).
     *   - Step-round finalized refreshes (RefreshFinalized with positive maxAge):
     *     max(caller maxAge, floor); depth-derived debounce and head backoff are
     *     not applied on demand refreshes.
     * When 0 (default), finalized polls keep their existing behavior on every path.
     */
    finalizedPollerDebounce?: Duration;
    /**
     * StrictStatePollerInterval enforces StatePollerInterval as a hard budget
     * ceiling for block clock head fetches on this upstream. When true, the
     * block clock will not borrow fetches from this upstream ahead of its
     * StatePollerInterval budget even when no other voter has budget left;
     * non-strict voters take those fetches first, and if every voter is strict
     * the clock sleeps until the soonest interval budget refreshes. Nil or
     * false (default) keeps existing behavior.
     */
    strictStatePollerInterval?: boolean;
    blockAvailability?: EvmBlockAvailabilityConfig;
    getLogsAutoSplittingRangeThreshold?: number;
    /**
     * TraceFilterAutoSplittingRangeThreshold proactively splits trace_filter and
     * arbtrace_filter requests whose block range exceeds this value into contiguous
     * sub-requests executed concurrently and merged before returning. Zero disables
     * the feature.
     */
    traceFilterAutoSplittingRangeThreshold?: number;
    skipWhenSyncing?: boolean;
    /**
     * SkipSyncingCheck disables eth_syncing polling for this upstream, treating it as always synced.
     * Use for nodes that always return a syncing object (e.g. Pharos/Antora) where the response is
     * misleading and causes circuit breaker false positives.
     */
    skipSyncingCheck?: boolean;
    /**
     * SkipStatePoller stops every request eRPC sends this upstream on its
     * own (latest/finalized/eth_syncing polls, earliest-block probes, block
     * clock head asks, selection-policy shadow probes), e.g. a fallback that
     * bills every request or a send-only endpoint. The upstream then has no
     * known block and casts no head vote; block-availability treats it as
     * unknown, so it stays selectable. Heads pushed by a WebSocket
     * subscription are still accepted.
     */
    skipStatePoller?: boolean;
    /**
     * HeadLagToleranceBlocks lets the block-availability gate send requests pinned up to N blocks
     * ABOVE this upstream's observed head instead of rerouting them as stale. Useful for upstreams
     * that follow the chain tightly but become able to serve a new block a moment after it is
     * announced elsewhere (they hold or briefly wait for the block internally): with a hard
     * head comparison every request pinned at head+1 in that moment is rerouted even though the
     * upstream would have answered it. 0 (default) keeps the exact head comparison.
     */
    headLagToleranceBlocks?: number;
    /**
     * PinLatestTag sends this upstream the network head as a concrete block number wherever a
     * state call (eth_call, eth_getBalance, ...) asks for "latest" or omits the block, and skips the
     * upstream when its blockAvailability upper bound is below that head or the head is unknown.
     * For an upstream whose own head lags the network: it answers only blocks it holds, and a block
     * it lacks fails as missing data so the next upstream answers, instead of an older "latest".
     * Never a request whose tag reaches upstreams as is (translateLatestTag: false, skip-interpolation).
     */
    pinLatestTag?: boolean;
    /**
     * SubscriptionSource sets when this ws/wss upstream pushes newHeads to
     * the chain tracker: off, onDemand (while a client tap needs every
     * block: eth_subscribe newHeads or logs, a gRPC block stream; it stops
     * 60s after the last one ends) or always (from network init). Anything
     * but off on another endpoint is refused at load: the block clock
     * fetches every upstream's head. Unset: onDemand for ws/wss endpoints,
     * off otherwise.
     */
    subscriptionSource?: SubscriptionSourceMode;
    /**
     * RequestFormat rewrites the params this upstream is sent into the request
     * form its client parses correctly; other upstreams, the cache and the
     * response keep the client's own params. Unset sends the params unchanged.
     * See EvmRequestFormat for the values.
     */
    requestFormat?: EvmRequestFormat;
    /**
     * Deprecated: never read at runtime. Configure data integrity via the network
     * `integrity` block instead. Retained only so existing YAML still parses.
     */
    integrity?: UpstreamIntegrityConfig;
    /**
     * @deprecated: use blockAvailability bounds instead; kept for config back-compat only
     */
    nodeType?: EvmNodeType;
    /**
     * @deprecated: should be removed in a future release
     */
    maxAvailableRecentBlocks?: number;
    queryShim?: EvmQueryShimConfig;
    /**
     * Multicall3 packs eth_calls bound for this upstream that share a block into one
     * Multicall3 aggregate3 eth_call, so a vendor billed per request is billed once
     * per pack. Nil (default) sends every eth_call alone.
     */
    multicall3?: EvmMulticall3Config;
    /**
     * CallGasCap is the most gas this upstream lets one eth_call use, in place
     * of the cap eRPC measures. Set it for a node that refuses gas above its
     * cap, which the probe cannot measure, or to correct a measure. 0
     * (default) measures it.
     */
    callGasCap?: number;
}
/**
 * EvmMulticall3Config bounds one pack. A call joins the open pack for its block,
 * and the pack is sent MaxWait after its first call or when it holds MaxCalls.
 * A call the pack cannot answer exactly (multicall failed, inner call reverted
 * or returned nothing) is sent alone, as it would be without packing.
 */
export interface EvmMulticall3Config {
    maxWait?: Duration;
    maxCalls?: number;
    /**
     * BypassContracts are target addresses whose calls are never packed, for
     * contracts that answer differently when the caller is Multicall3 instead
     * of the zero address (msg.sender or caller-code checks) without reverting.
     * Contracts that revert inside a pack but succeed alone are learned at
     * runtime and need no entry.
     */
    bypassContracts?: string[];
}
/**
 * EvmQueryShimConfig lets an upstream serve the sub-requests (eth_getBlockByNumber,
 * eth_getBlockReceipts, eth_getLogs, debug_traceBlockByNumber) the
 * eth_query* executor issues when no native QueryService upstream answers. The
 * sub-requests go through the network like any request; the budget bounds the
 * work of one MIP-16 page.
 */
export interface EvmQueryShimConfig {
    enabled?: boolean;
    allowedMethods?: string[];
    /**
     * MaxBlocksPerPage is the budget of blocks one page may scan. A page that
     * reaches it ends at the last scanned block.
     */
    maxBlocksPerPage?: number;
    /**
     * MaxPageDuration is the budget of time one page may scan. A page that
     * reaches it ends at the last complete block, or fails with -32005 when no
     * block completed.
     */
    maxPageDuration?: Duration;
}
/**
 * EvmBlockAvailability defines optional lower/upper block availability expressions for an upstream.
 * Presence of lower/upper implies the feature is active. When both are nil, it's effectively off
 */
export interface EvmBlockAvailabilityConfig {
    lower?: EvmAvailabilityBoundConfig;
    upper?: EvmAvailabilityBoundConfig;
}
/**
 * EvmBound represents a single bound definition.
 * Exactly one of ExactBlock, LatestMinus, EarliestPlus should be set.
 * UpdateRate only applies to earliestBlockPlus bounds: 0 means freeze at first evaluation; >0 means recompute on that cadence.
 * For latestBlockMinus, updateRate is ignored: bounds are computed on-demand using the continuously-updated latest block from evmStatePoller.
 */
export type EvmAvailabilityProbeType = string;
export declare const EvmProbeBlockHeader: EvmAvailabilityProbeType;
export declare const EvmProbeEventLogs: EvmAvailabilityProbeType;
export declare const EvmProbeCallState: EvmAvailabilityProbeType;
export declare const EvmProbeTraceData: EvmAvailabilityProbeType;
export interface EvmAvailabilityBoundConfig {
    exactBlock?: number;
    latestBlockMinus?: number;
    earliestBlockPlus?: number;
    probe?: EvmAvailabilityProbeType;
    updateRate?: Duration;
}
/**
 * SubscriptionSourceMode is when a ws/wss upstream pushes newHeads
 * (evm.subscriptionSource).
 */
export type SubscriptionSourceMode = string;
export declare const SubscriptionSourceOff: SubscriptionSourceMode;
export declare const SubscriptionSourceOnDemand: SubscriptionSourceMode;
export declare const SubscriptionSourceAlways: SubscriptionSourceMode;
export interface FailsafeConfig {
    matchMethod?: string;
    matchFinality?: DataFinalityState[];
    /**
     * MatchCommitment scopes a network-scope policy by the Solana commitment
     * erpc pins on the wire: the caller's value, else the svm.commitment default
     * that injection writes, else "none". Empty = any. Values are OR-ed and
     * exact (confirmed does not match processed). Non-SVM requests and SVM
     * write methods (sendTransaction, simulateTransaction, requestAirdrop) are "none".
     * Rejected at upstream and connector scopes.
     */
    matchCommitment?: ('none' | 'processed' | 'confirmed' | 'finalized')[];
    /**
     * MatchRequestKind "user", "*" or "" matches every client request: no
     * eRPC-own request (tracker fetch, head poll, probe) goes through a
     * failsafe policy. "internal" is refused at load.
     */
    matchRequestKind?: 'user' | '*';
    retry?: RetryPolicyConfig;
    circuitBreaker?: CircuitBreakerPolicyConfig;
    timeout?: TimeoutPolicyConfig;
    hedge?: HedgePolicyConfig;
    consensus?: ConsensusPolicyConfig;
}
/**
 * NetworkFailsafeConfig is the scope-specific alias for network-level
 * failsafe policies. By convention, CircuitBreaker is not used at this
 * scope (use upstream-scope breakers instead); validation enforces this.
 */
export type NetworkFailsafeConfig = FailsafeConfig;
/**
 * UpstreamFailsafeConfig is the scope-specific alias for per-upstream
 * failsafe policies. By convention, Consensus is not used at this
 * scope (consensus is a network-scope concern only); validation
 * enforces this.
 */
export type UpstreamFailsafeConfig = FailsafeConfig;
/**
 * CacheFailsafeConfig is the scope-specific alias for cache-connector
 * failsafe policies. Timeout.Duration and Hedge.Delay support quantile
 * (dynamic) mode at this scope, resolved from a per-executor latency
 * tracker fed by the connector's own operations (see data/cache_executor.go).
 * Consensus is not supported here; validation enforces this.
 */
export type CacheFailsafeConfig = FailsafeConfig;
export interface RetryPolicyConfig {
    maxAttempts: number;
    delay?: Duration;
    backoffMaxDelay?: Duration;
    backoffFactor?: number;
    jitter?: Duration;
    /**
     * EmptyResultAccept lists methods for which an absent (`null`) or unverified
     * empty-set (`[]`) result should be accepted immediately without sweeping or
     * retrying. Valid scalar zeros ("0x0", "0x", 0, false), range-query empty
     * sets ("[]"), and verified empty blocks are already accepted automatically
     * via ResultPresence classification and do not need to be listed here.
     */
    emptyResultAccept?: string[];
    /**
     * EmptyResultMaxAttempts limits total attempts when retries are triggered due to empty responses.
     */
    emptyResultMaxAttempts?: number;
    /**
     * EmptyResultDelay is the fixed fallback delay before retrying when the requested
     * data isn't on the upstream yet — an empty/missing-data point-lookup OR an
     * ErrUpstreamBlockUnavailable (same root cause: the block/tx isn't produced or
     * indexed yet). Retries prefer the dynamic block-time delay (EMA block time ×
     * Evm.BlockUnavailableDelayMultiplier); this fixed value is used only before that
     * estimate warms up. (Supersedes the now-deprecated BlockUnavailableDelay.)
     */
    emptyResultDelay?: Duration;
    /**
     * EmptyResultRecheckCache re-reads the cache after a data-not-yet-available
     * retry delay (empty / missing-data / block-unavailable), before the upstream
     * sweep runs again. A block-backed cache connector that ingests the tip within
     * about one block time then serves the retry instead of a remote upstream.
     * Off by default: for a purely remote cache it is a wasted extra read. Not
     * applied inside consensus rounds, where a cache hit would carry no upstream vote.
     */
    emptyResultRecheckCache?: boolean;
}
export interface CircuitBreakerPolicyConfig {
    failureThresholdCount: number;
    failureThresholdCapacity: number;
    halfOpenAfter?: Duration;
    successThresholdCount: number;
    successThresholdCapacity: number;
}
/**
 * TimeoutPolicyConfig is the timeout policy. Duration is the unified
 * AdaptiveDuration — a scalar shorthand ("5s") or an object form
 * ({base, quantile, min, max}) for adaptive caps driven by per-method
 * latency quantiles.
 * Wire format also accepts the legacy flat form
 * (`duration: 5s, quantile: 0.99, minDuration: 200ms, maxDuration: 10s`)
 * — siblings get folded into Duration at YAML/JSON unmarshal time.
 */
export interface TimeoutPolicyConfig {
    duration?: Duration | AdaptiveDuration;
}
/**
 * HedgePolicyConfig is the hedge policy. Delay is the unified
 * AdaptiveDuration — scalar shorthand ("100ms") or object form
 * ({base, quantile, min, max}) for quantile-driven hedge timing.
 * Wire format also accepts the legacy flat form
 * (`delay: 100ms, quantile: 0.95, minDelay: 50ms, maxDelay: 2s`) —
 * siblings get folded into Delay at YAML/JSON unmarshal time.
 */
export interface HedgePolicyConfig {
    delay?: Duration | AdaptiveDuration;
    maxCount: number;
    /**
     * SkipTags excludes upstreams carrying any matching tag (exact or glob, e.g.
     * "tier:expensive") from speculative hedge attempts (idx > 0). Primary and
     * failover attempts are unaffected, so expensive upstreams remain available
     * for genuine failover while speculative latency hedges stay on cheaper tiers.
     */
    skipTags?: string[];
    /**
     * SkipOnRetry, when true, skips hedging on network retry attempts
     * (attempt > 0). Attempt 0 still hedges for tail-latency protection while
     * retries run directly without multiplying load by retries × (1 + maxCount).
     */
    skipOnRetry?: boolean;
    /**
     * StopOnFastFailure, when true, ends the hedge race immediately on a
     * non-consensus sweep when all in-flight attempts finish (pending == 0)
     * before the next hedge timer fires, returning straight to the outer retry
     * policy instead of sleeping for hedgeDelay to run a duplicate full sweep.
     */
    stopOnFastFailure?: boolean;
}
export type ConsensusLowParticipantsBehavior = string;
export declare const ConsensusLowParticipantsBehaviorReturnError: ConsensusLowParticipantsBehavior;
export declare const ConsensusLowParticipantsBehaviorAcceptMostCommonValidResult: ConsensusLowParticipantsBehavior;
export declare const ConsensusLowParticipantsBehaviorPreferBlockHeadLeader: ConsensusLowParticipantsBehavior;
export declare const ConsensusLowParticipantsBehaviorOnlyBlockHeadLeader: ConsensusLowParticipantsBehavior;
export type ConsensusDisputeBehavior = string;
export declare const ConsensusDisputeBehaviorReturnError: ConsensusDisputeBehavior;
export declare const ConsensusDisputeBehaviorAcceptMostCommonValidResult: ConsensusDisputeBehavior;
export declare const ConsensusDisputeBehaviorPreferBlockHeadLeader: ConsensusDisputeBehavior;
export declare const ConsensusDisputeBehaviorOnlyBlockHeadLeader: ConsensusDisputeBehavior;
export interface ConsensusPolicyConfig {
    maxParticipants: number;
    agreementThreshold?: number;
    disputeBehavior?: ConsensusDisputeBehavior;
    lowParticipantsBehavior?: ConsensusLowParticipantsBehavior;
    punishMisbehavior?: PunishMisbehaviorConfig;
    disputeLogLevel?: string;
    ignoreFields?: {
        [key: string]: string[];
    };
    preferNonEmpty?: boolean;
    preferLargerResponses?: boolean;
    misbehaviorsDestination?: MisbehaviorsDestinationConfig;
    /**
     * PreferHighestValueFor specifies methods that should use highest-value comparison
     * instead of hash-based consensus. Map key is method name, value is array of field paths.
     * Field paths: "result" for direct result value (e.g., eth_getTransactionCount returns hex),
     * or field name for nested result objects (e.g., "nonce" for result.nonce).
     * When multiple fields are specified, they act as tie-breakers in order.
     */
    preferHighestValueFor?: {
        [key: string]: string[];
    };
    /**
     * BlockEvidenceFields is an opt-in that weakens the empty-outside-retention
     * waiver. It names, per method, the response field paths that carry the
     * winning answer's own block number ("result", a flat field such as
     * "blockNumber", or "*.field" for array results). When neither the request
     * nor a non-winner gives the waiver a block, it trusts this one. The
     * agreeing upstreams then vouch for their own claim: two that collude can
     * get a fabricated hash lookup served. A non-winner that contradicts the
     * block still fails the waiver closed.
     */
    blockEvidenceFields?: {
        [key: string]: string[];
    };
    /**
     * FireAndForget when true, allows consensus to return a response to the client immediately
     * upon short-circuit, but does NOT cancel in-flight requests to other upstreams.
     * This is useful for write operations like eth_sendRawTransaction where you want to
     * broadcast the transaction to as many nodes as possible while still returning quickly.
     * Default is false (normal behavior - cancel remaining requests on short-circuit).
     * An explicit false overlays a true base under extends; an omitted field does not.
     */
    fireAndForget?: boolean;
    /**
     * LazyParticipants, when true on a K-of-N policy (maxParticipants > agreementThreshold),
     * launches only the minimum initial wave required for a strictly unassailable quorum
     * (max(agreementThreshold, floor(maxParticipants/2) + 1, promotedRequiredParticipants))
     * and holds remaining tiebreaker slots in reserve. Reserve slots are launched
     * immediately when the initial wave cannot short-circuit (upstream failure,
     * empty response, disagreement, composition dispute) or when TiebreakerDelay
     * (or half of an armed wait cap) elapses while waiting on a slow participant.
     * Automatically falls back to eager dispatch when fireAndForget,
     * preferLargerResponses, preferHighestValueFor, tx broadcast, or
     * requiredParticipants with minAgreement > 0 applies.
     * Default is false (eager dispatch of all maxParticipants).
     */
    lazyParticipants?: boolean;
    /**
     * TiebreakerDelay caps how long a lazyParticipants round waits before launching
     * a reserve tiebreaker slot when the initial wave has not yet short-circuited
     * (protecting tail latency against a stalled initial-wave upstream). Accepts a
     * duration scalar ("50ms") or an AdaptiveDuration object ({base, quantile, min, max}).
     * Ignored when LazyParticipants is false.
     */
    tiebreakerDelay?: Duration | AdaptiveDuration;
    /**
     * MaxWaitOnResult caps how long consensus waits for additional participants
     * AFTER at least one non-empty response has arrived. Use this to bound
     * p99 latency when most upstreams are fast but one is a slow straggler:
     * once a real answer is in hand, give the rest at most this long to
     * confirm or dispute, then resolve with what we have.
     * Accepts a duration scalar ("200ms") or an AdaptiveDuration object
     * ({base, quantile, min, max}) for adaptive caps driven by per-method
     * latency quantiles. Defaults are applied when consensus is configured
     * but this field is omitted — see common/defaults.go.
     */
    maxWaitOnResult?: Duration | AdaptiveDuration;
    /**
     * MaxWaitOnEmpty caps how long consensus waits for additional participants
     * AFTER the first response (of any kind — empty, error, or non-empty)
     * has arrived. Typically set larger than MaxWaitOnResult because an
     * operator is more patient when no useful data is in hand yet.
     * Same shape as MaxWaitOnResult; defaults applied when consensus is set.
     */
    maxWaitOnEmpty?: Duration | AdaptiveDuration;
    /**
     * RequiredParticipants enforces a minimum number of consensus
     * participants carrying a given tag. Each entry says "at least
     * `minParticipants` of the upstreams that participate must match
     * `tag`". The engine front-loads enough tag-matching upstreams into
     * the participant set so the first `maxParticipants` drawn satisfy
     * every entry — without changing `maxParticipants` itself.
     * Best-effort and governed by the EXISTING consensus behaviors: if a
     * required group has fewer healthy upstreams than requested (or the
     * quotas can't all fit within `maxParticipants`), consensus simply
     * runs with what it can promote and the resulting participation is
     * handled by `lowParticipantsBehavior` / `agreementThreshold` exactly
     * like any other low-participation tick. Empty (default) = disabled.
     */
    requiredParticipants?: (ConsensusRequiredParticipant | undefined)[];
    /**
     * Extends names a one-level base for this named policy: another entry in
     * `policies`, or "default" for the inline consensus block. Resolved at
     * load (SetDefaults): the base is copied, this policy's set fields overlay
     * it (explicit requiredParticipants: [] clears quotas), then defaults run
     * on the result. Without Extends a named policy starts from stock defaults,
     * not the inline block — operators who want the shared hygiene say
     * extends: default explicitly (feature §2). Only meaningful on named
     * policies; ignored on the inline block.
     */
    extends?: string;
    /**
     * CustomPolicy, when set, enables the pre-round consensus-policy selector.
     * Its EvalFunction is freeform operator JS `(ctx) => string | null` run once
     * per request before fan-out; the returned name selects one of the named
     * `Policies` to govern the round. An empty/null result, an unknown name, or
     * any eval failure falls closed to THIS (the enclosing/inline) config, which
     * is therefore the strictest default. Nil (default) = selector disabled and
     * the inline config governs every round.
     */
    customPolicy?: ConsensusCustomPolicyConfig;
    /**
     * Policies is the set of named policies the selector can choose from. Each
     * value is a full ConsensusPolicyConfig; the selector's returned name keys
     * into this map. Names not present here resolve to the inline default
     * (fail-closed). Nested CustomPolicy/Policies on a named policy are ignored —
     * selection happens once, at the top level. Empty (default) = no named
     * policies (only the inline default exists).
     */
    policies?: {
        [key: string]: ConsensusPolicyConfig | undefined;
    };
    /**
     * CacheableResponses marks whether responses produced under this policy may
     * be persisted by the cache. Consensus.Run stamps the winning response with
     * this value; Cache.Set combines it with cachingStrategy (feature
     * cacheable-responses). Omit defaults: inline / fail-closed "default" →
     * true; named policies.* → false (stamped before extends so extends:default
     * does not inherit the inline true).
     */
    cacheableResponses?: boolean;
}
/**
 * ConsensusDefaultPolicyName is the reserved label reported (metric +
 * X-ERPC-Consensus-Policy header) whenever a round runs under the inline
 * default policy — either because the eval returned null or because it fell
 * closed. It cannot be used as a key in consensus.policies, so the label
 * stays unambiguous between "selector chose the policy named default" and
 * "selector fell closed to the inline default".
 */
export declare const ConsensusDefaultPolicyName = "default";
/**
 * ConsensusCustomPolicyConfig configures the pre-round consensus-policy
 * selector. EvalFunction is the operator-supplied JS expression evaluating to
 * `(ctx) => string | null`; EvalTimeout caps its wall-clock per request (an
 * overrun fails closed to the default policy). See common/defaults.go for the
 * EvalTimeout default.
 */
export interface ConsensusCustomPolicyConfig {
    evalFunction: string;
    evalTimeout?: Duration;
}
/**
 * ConsensusRequiredParticipant is one tag-quota entry for
 * `consensus.requiredParticipants`. `Tag` is a glob pattern (`*`, `?`)
 * matched against each upstream's `tags`; `MinParticipants` is the minimum
 * number of matching upstreams that must be in the consensus participant
 * set (pool quota, best-effort). `MinAgreement` is the minimum number of
 * matching upstreams that must be part of the WINNING response group
 * (winner-composition quota, hard-enforced: a winner that does not satisfy
 * it becomes a composition dispute regardless of disputeBehavior). A single
 * upstream can satisfy multiple entries it matches.
 */
export interface ConsensusRequiredParticipant {
    tag: string;
    minParticipants: number;
    minAgreement?: number;
    /**
     * WaiveAgreementOnMissingData, when true, waives this entry's MinAgreement
     * winner-composition quota for a round in which at least MinAgreement
     * distinct tag-matching participants returned ErrEndpointMissingData and
     * no matching participant returned data. Sibling errors do not block the
     * count; a matching successful result holds the quota so disagreement
     * cannot be waived away. When no non-empty group meets threshold, releasing
     * the quota also lets a lone at-threshold permanent MissingData group (e.g.
     * archive skip -32009) win over waived transient abstainers (e.g. pruned
     * internals -32001) without weakening the permanence split for unwaived
     * peers. Default false = the quota is never waived (strict).
     */
    waiveAgreementOnMissingData?: boolean;
    /**
     * WaiveAgreementOnEmptyOutsideRetention, when true, waives this entry's
     * MinAgreement quota for a round in which at least MinAgreement distinct
     * tag-matching participants returned an EMPTY result, no matching
     * participant returned a non-empty result, AND the block is older than
     * RetentionBlocks behind the observed chain head. It lets an abstainer that
     * legitimately pruned old history (e.g. post-EIP-4444) fall out of the
     * quota without weakening the quota for recent data — a null on a recent
     * block still holds the quota and disputes. The block is the one the
     * client's request names. A hash lookup names none, so its answer's block
     * counts only once an upstream outside the agreeing set confirms it;
     * agreeing upstreams cannot fabricate the proof unless the policy opts
     * into BlockEvidenceFields. Tag requests never waive.
     * A matching sibling that returned data also holds the quota (that is a
     * real vote, not a prune). Sibling errors do not block the empty count.
     * Requires RetentionBlocks > 0.
     * Default false = the quota is never waived on empty (strict).
     */
    waiveAgreementOnEmptyOutsideRetention?: boolean;
    /**
     * RetentionBlocks is the depth, in blocks behind the observed chain head,
     * that this participant is expected to retain. It defines the boundary for
     * WaiveAgreementOnEmptyOutsideRetention: a requested block is "outside
     * retention" when head - requestedBlock > RetentionBlocks. Only meaningful
     * when WaiveAgreementOnEmptyOutsideRetention is set. Default 0 = no
     * retention boundary (the empty-waiver never fires).
     */
    retentionBlocks?: number;
}
export type MisbehaviorsDestinationType = string;
export declare const MisbehaviorsDestinationTypeFile: MisbehaviorsDestinationType;
export declare const MisbehaviorsDestinationTypeS3: MisbehaviorsDestinationType;
export interface MisbehaviorsDestinationConfig {
    /**
     * Type of destination: "file" or "s3"
     */
    type: 'file' | 's3';
    /**
     * Path for file destination, or S3 URI (s3://bucket/prefix/) for S3 destination
     */
    path: string;
    /**
     * Pattern for generating file names. Supports placeholders:
     * {dateByHour} - formatted as 2006-01-02-15
     * {dateByDay} - formatted as 2006-01-02
     * {method} - the RPC method name
     * {networkId} - the network ID with : replaced by _
     * {instanceId} - unique instance identifier
     */
    filePattern?: string;
    /**
     * S3-specific settings for bulk flushing
     */
    s3?: S3FlushConfig;
}
export interface S3FlushConfig {
    /**
     * Maximum number of records to buffer before flushing (default: 100)
     */
    maxRecords?: number;
    /**
     * Maximum size in bytes to buffer before flushing (default: 1MB)
     */
    maxSize?: number;
    /**
     * Maximum time to wait before flushing buffered records (default: 60s)
     */
    flushInterval?: Duration;
    /**
     * AWS region for S3 bucket (defaults to AWS_REGION env var)
     */
    region?: string;
    /**
     * Custom S3 endpoint URL for S3-compatible providers (Tigris, MinIO, R2, …).
     * Empty = real AWS S3. When set, path-style addressing is used.
     */
    endpoint?: string;
    /**
     * AWS credentials config (optional). If not specified, uses standard AWS credential chain:
     * 1. Environment variables (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY)
     * 2. IAM role (for EC2/ECS/EKS)
     * 3. Shared credentials file (~/.aws/credentials)
     * Supported modes: "env", "file", "secret"
     */
    credentials?: AwsAuthConfig;
    /**
     * Content type for uploaded files (default: "application/jsonl")
     */
    contentType?: string;
}
export interface PunishMisbehaviorConfig {
    disputeThreshold: number;
    disputeWindow?: Duration;
    sitOutPenalty?: Duration;
}
export interface RateLimiterConfig {
    store?: RateLimitStoreConfig;
    budgets: RateLimitBudgetConfig[];
}
export interface RateLimitBudgetConfig {
    id: string;
    rules?: RateLimitRuleConfig[];
    /**
     * CreditUnits prices methods for this budget's countMode: credit rules. "*"
     * is the fallback, an unpriced method costs 1, and a method priced 0 is
     * exempt. An upstream on rateLimitCountMode: credit prices from its vendor
     * instead and may not combine the two.
     */
    creditUnits?: {
        [key: string]: number;
    };
    /**
     * GetLogsMaxAllowedRange, when > 0, overrides evm.getLogsMaxAllowedRange for
     * requests whose user is assigned to this budget across all EVM networks
     * unless a more specific entry in GetLogsMaxAllowedRangeByNetwork matches.
     */
    getLogsMaxAllowedRange?: number;
    /**
     * GetLogsMaxAllowedRangeByNetwork overrides evm.getLogsMaxAllowedRange for
     * specific EVM networks (keyed by network ID, network alias, or wildcard
     * pattern such as "evm:1" or "evm:*") for requests whose user is assigned to
     * this budget. Exact network ID matches win over exact alias matches, which
     * win over wildcard patterns; among multiple matching wildcards the smallest
     * positive limit wins.
     */
    getLogsMaxAllowedRangeByNetwork?: {
        [key: string]: number;
    };
}
export interface RateLimitRuleConfig {
    method: string;
    maxCount: number;
    /**
     * Period is the canonical period selector. Supported: second, minute, hour, day, week, month, year
     */
    period: RateLimitPeriod;
    waitTime?: Duration;
    perIP?: boolean;
    perUser?: boolean;
    perNetwork?: boolean;
    /**
     * CountMode selects what this rule counts. "request" charges 1 per call and
     * counts per method. "credit" charges the method's cost from the budget's
     * creditUnits and pools all methods into one counter, making maxCount a
     * wallet. Empty inherits the caller's mode.
     */
    countMode?: RateLimitCountMode;
}
/**
 * RateLimitPeriod enumerates supported periods for rate limiting.
 * It is an int enum to enable strong typing in TypeScript generation, while
 * marshaling to JSON/YAML as human-readable strings like "second", "minute", etc.
 */
export type RateLimitPeriod = number;
export declare const RateLimitPeriodSecond: RateLimitPeriod;
export declare const RateLimitPeriodMinute: RateLimitPeriod;
export declare const RateLimitPeriodHour: RateLimitPeriod;
export declare const RateLimitPeriodDay: RateLimitPeriod;
export declare const RateLimitPeriodWeek: RateLimitPeriod;
export declare const RateLimitPeriodMonth: RateLimitPeriod;
export declare const RateLimitPeriodYear: RateLimitPeriod;
export interface ProxyPoolConfig {
    id: string;
    urls: string[];
}
export interface MethodsConfig {
    preserveDefaultMethods?: boolean;
    definitions?: {
        [key: string]: CacheMethodConfig | undefined;
    };
}
export interface NetworkConfig {
    architecture: TsNetworkArchitecture;
    rateLimitBudget?: string;
    failsafe?: (FailsafeConfig | undefined)[];
    evm?: EvmNetworkConfig;
    svm?: SvmNetworkConfig;
    selectionPolicy?: SelectionPolicyConfig;
    directiveDefaults?: DirectiveDefaultsConfig;
    alias?: string;
    methods?: MethodsConfig;
    multiplexing?: boolean;
    staticResponses?: (StaticResponseConfig | undefined)[];
    failover?: FailoverConfig;
    /**
     * Integrity overrides the project-wide data-integrity configuration for this
     * network. Merges over the project block (network wins).
     */
    integrity?: IntegrityConfig;
    /**
     * CacheKeySuffix, when set, is inserted into the JSON-RPC cache partition
     * key as {networkId}:{suffix}:{blockRef} so two networks that share a
     * chainId (and a Redis) do not collide. Empty keeps {networkId}:{blockRef}.
     * When {networkId}:{suffix} is itself a valid network id, colons in the
     * network id are escaped; see CachePartitionKey.
     */
    cacheKeySuffix?: string;
    /**
     * MaxClientBatchSize caps how many requests one client JSON-RPC batch may
     * address to this network. Unset inherits networkDefaults; unset there or
     * 0 means no limit. An over-limit batch runs none of its requests.
     * Distinct from upstream jsonRpc.batchMaxSize, which shapes the batches
     * eRPC itself sends to an upstream.
     */
    maxClientBatchSize?: number;
    /**
     * MaxResponseBytes caps one upstream JSON-RPC response body in bytes,
     * counted after gzip decompression. Unset inherits networkDefaults; unset
     * there or 0 means no limit. Reading stops as soon as the limit is crossed
     * so oversized responses cannot exhaust proxy memory.
     */
    maxResponseBytes?: number;
    /**
     * PollDemandCooldown is how long the network's upstreams keep their state
     * polls after its last client request on this instance (spec §6.8 poll
     * demand).
     */
    pollDemandCooldown?: Duration;
}
/**
 * StaticResponseConfig declares a canned JSON-RPC response for a specific
 * (method, params) pair on a network. When an inbound request matches, the
 * configured response is returned immediately and no upstream is contacted.
 * Useful for chains that deviate from client assumptions (for example, chains
 * whose genesis block is not 0) where probing upstreams would yield errors
 * or inconsistent data.
 */
export interface StaticResponseConfig {
    method: string;
    params?: any[];
    response?: StaticResponseBodyConfig;
}
/**
 * StaticResponseBodyConfig holds the JSON-RPC payload to serve. Exactly one
 * of Result or Error must be set.
 */
export interface StaticResponseBodyConfig {
    result?: any;
    error?: StaticResponseErrorConfig;
}
/**
 * StaticResponseErrorConfig mirrors a JSON-RPC error object.
 */
export interface StaticResponseErrorConfig {
    code: number;
    message: string;
    data?: any;
}
export interface DirectiveDefaultsConfig {
    retryEmpty?: boolean;
    retryPending?: boolean;
    skipCacheRead?: any;
    useUpstream?: string;
    skipInterpolation?: boolean;
    skipConsensus?: boolean;
    /**
     * Validation: Block Integrity
     */
    enforceHighestBlock?: boolean;
    enforceGetLogsBlockRange?: boolean;
    enforceNonNullTaggedBlocks?: boolean;
    /**
     * --- Deprecated data-integrity validation flags ---
     * Deprecated: data integrity is now configured via the `integrity` block
     * (projects[].integrity / networks[].integrity). These per-check flags are
     * retained only so existing YAML still parses. At startup the flags that map
     * to a current check are translated into `integrity.checks` by
     * migrateLegacyIntegrityChecks (an explicit `integrity` block wins per check);
     * they are NOT read at runtime, except validateTransactionsRoot: false,
     * which also says the network's roots are not Ethereum's trie, so the
     * chain tracker takes gasUsed 0 as an empty block. The receipt-count /
     * expected-block / receipt-to-transaction flags have no equivalent in
     * the new model and are accepted but ignored. See
     * docs/pages/config/failsafe/integrity.mdx.
     */
    validateTransactionsRoot?: boolean;
    validateHeaderFieldLengths?: boolean;
    validateTransactionFields?: boolean;
    validateTransactionBlockInfo?: boolean;
    enforceLogIndexStrictIncrements?: boolean;
    validateTxHashUniqueness?: boolean;
    validateTransactionIndex?: boolean;
    validateLogFields?: boolean;
    validateLogsBloomEmptiness?: boolean;
    validateLogsBloomMatch?: boolean;
    validateReceiptTransactionMatch?: boolean;
    validateContractCreation?: boolean;
    receiptsCountExact?: number;
    receiptsCountAtLeast?: number;
    validationExpectedBlockHash?: string;
    validationExpectedBlockNumber?: number;
}
/**
 * SvmNetworkConfig mirrors EvmNetworkConfig for SVM networks.
 * Most fields are Solana-specific and do not have EVM equivalents.
 */
export interface SvmNetworkConfig {
    /**
     * Chain identifies which SVM chain this network runs on. Defaults to "solana"
     * when empty for backward compatibility. Set explicitly for forks/variants
     * such as "fogo" or "eclipse" so eRPC can host multiple SVM chains side by
     * side without network-ID or cache-key collisions.
     * When Chain is empty or "solana", the derived NetworkId is "svm:<cluster>"
     * — identical to the pre-multi-chain format. For any other Chain value the
     * NetworkId is "svm:<chain>:<cluster>".
     */
    chain?: string;
    /**
     * Cluster the upstreams of this network serve (e.g. "mainnet-beta", "devnet").
     * The NetworkId is derived from this value together with Chain — see the
     * Chain field above for the exact format.
     */
    cluster?: string;
    /**
     * Commitment is the default commitment level injected into requests whose params
     * omit one. One of "finalized", "confirmed", "processed". No default: when unset,
     * no commitment is injected and each upstream's own server-side default governs
     * (Solana's is "finalized"). Set this to pin one commitment across all upstreams
     * so the cache and consensus key on identical data regardless of vendor defaults;
     * note that doing so makes finality classification track the configured level.
     */
    commitment?: string;
    /**
     * StatePollerDebounce sets the minimum interval between polls of an upstream's
     * slot/health view. Default: 400ms (one slot).
     */
    statePollerDebounce?: Duration;
    /**
     * SkipProcessedSlotProbe skips the state poller's getSlot(processed)
     * probe and lets the finalized probe feed LatestSlot. Default false
     * (probe runs) — correct for any finality gap. Set true only on chains
     * finalizing within ~1 slot of the processed tip (Alpenglow); on
     * ~32-slot-gap chains (TowerBFT) it shifts the shred-lag cordon and
     * availability windows by that gap. Plain bool: unset and false are the
     * same (poll), matching the opt-in skip framing.
     */
    skipProcessedSlotProbe?: boolean;
    /**
     * IdempotentTransactionBroadcast enables idempotency handling for SVM
     * sendTransaction / sendRawTransaction. When enabled (default), preflight
     * AlreadyProcessed rejections are converted into synthetic success responses
     * carrying the signed transaction's first base58 signature so broadcast
     * fan-out and client retries remain idempotent.
     * Set to false to disable this behavior and return raw upstream errors.
     */
    idempotentTransactionBroadcast?: boolean;
    /**
     * MaxFinalizedSlotLag bounds how many slots an upstream's FinalizedSlot may
     * trail the pool's highest FinalizedSlot before it is excluded from
     * consensus voting on finalized data. Only applied when a consensus policy
     * is active AND the request's resolved finality is Finalized.
     * Pointer so an explicit 0 is distinguishable from "unset": nil takes the
     * 100-slot default (filled by SetDefaults, the only place that materializes
     * it), an explicit 0 disables the filter entirely. A plain int64 collapses
     * those two cases and makes the documented disable switch unreachable.
     * Readers downstream of SetDefaults just check `lag != nil && *lag > 0`.
     */
    maxFinalizedSlotLag?: number;
    /**
     * EnforceBlockAvailability controls whether the networkPreForward_getBlock
     * guard is active. When enabled (default), getBlock/getConfirmedBlock
     * requests for slots above the highest indexed slot known to any upstream
     * are short-circuited with ErrEndpointMissingData before hitting providers
     * — saving quota and triggering the 500ms indexing-lag retry immediately.
     * Set to false to disable the guard when ShredInsertSlot tracking is
     * unavailable or unreliable on a given deployment.
     */
    enforceBlockAvailability?: boolean;
}
/**
 * SvmUpstreamConfig carries per-upstream SVM settings.
 */
export interface SvmUpstreamConfig {
    /**
     * Chain identifies which SVM chain this upstream serves. Must match the
     * network-level Chain. Empty defaults to "solana" for backward compat.
     */
    chain?: string;
    /**
     * Cluster this upstream serves. Must match the network-level cluster for the
     * upstream to be eligible.
     */
    cluster?: string;
    /**
     * CheckGenesisHash opts unknown clusters in to runtime validation via getGenesisHash
     * at bootstrap. Known clusters (mainnet-beta, devnet, testnet) are always validated
     * regardless of this flag: a single getGenesisHash RPC runs at bootstrap and is
     * compared against the hardcoded genesis-hash table — a mismatch OR a fetch failure
     * fails the upstream, catching nodes mis-pointed at the wrong cluster (and refusing
     * to register one we could not verify). For unknown clusters the same check (with
     * no table comparison) runs only when this flag is set; otherwise it is skipped so
     * private/local clusters with no published genesis hash still work.
     */
    checkGenesisHash?: boolean;
    /**
     * StatePollerDebounce is a hard per-upstream override for the poll fan-out
     * gate. When non-zero it short-circuits networks[*].svm.statePollerDebounce
     * for this upstream only (same precedence shape as upstreams[*].evm.statePollerDebounce).
     * Zero / omit inherits the network debounce after defaults. Does not disable
     * the poller — 0 means inherit, never "off".
     */
    statePollerDebounce?: Duration;
    /**
     * BlockAvailability is an operator restriction on the slot window this
     * upstream may serve. Only what the operator declares is enforced; the
     * upstream's oldest stored block (getBlocksWithLimit(0, 1)) is probed for
     * every upstream and anchors a firstAvailableSlotPlus bound, mirroring EVM's
     * earliestBlockPlus. Unknown floor = unbounded.
     */
    blockAvailability?: SvmBlockAvailabilityConfig;
    /**
     * SkipStatePoller turns off background polling (getSlot, getHealth,
     * getMaxShredInsertSlot, the first-available-slot probe) for this
     * upstream, e.g. a fallback that bills every request. The upstream then
     * has no known slot, which the slot filters treat as unknown, so it stays
     * selectable. Genesis-hash validation (checkGenesisHash) still runs.
     */
    skipStatePoller?: boolean;
}
/**
 * SvmBlockAvailabilityConfig is the per-upstream declared slot window.
 * Presence of lower/upper implies the restriction is active. When both are
 * nil, it is effectively off.
 */
export interface SvmBlockAvailabilityConfig {
    lower?: SvmAvailabilityBoundConfig;
    upper?: SvmAvailabilityBoundConfig;
}
/**
 * SvmAvailabilityBoundConfig is a single declared slot bound.
 * Exactly one of ExactSlot, LatestSlotMinus, FirstAvailableSlotPlus must be set.
 * UpdateRate applies only to firstAvailableSlotPlus: how often the floor it
 * anchors on is re-probed. 0 freezes it after the first observation, as EVM.
 */
export interface SvmAvailabilityBoundConfig {
    exactSlot?: number;
    latestSlotMinus?: number;
    firstAvailableSlotPlus?: number;
    updateRate?: Duration;
}
export interface EvmNetworkConfig {
    chainId: number;
    fallbackFinalityDepth?: number;
    fallbackStatePollerDebounce?: Duration;
    /**
     * HeadClockMinInterval sets a minimum spacing (floor) between block clock
     * head fetches on this network. When > 0, the block clock paces fetches to
     * at most once per HeadClockMinInterval instead of every block time, and
     * passes that pace to Head Mesh freshness/lease checks. 0 (default) keeps
     * existing per-block pacing.
     */
    headClockMinInterval?: Duration;
    integrity?: EvmIntegrityConfig;
    /**
     * ServedTip configures how the network derives the "latest"/"finalized"
     * block it advertises to clients (and enforces via block-availability).
     * Nil uses the defaults: quorum 2, regression guard on, no guarantees. See
     * EvmServedTipConfig.
     */
    servedTip?: EvmServedTipConfig;
    /**
     * ChainTracker configures the network's chain trackers: how far back they
     * hold the chain and follow reorgs.
     */
    chainTracker?: EvmChainTrackerConfig;
    /**
     * VirtualFilters configures eRPC-managed stateful EVM filters
     * (eth_newFilter, eth_newBlockFilter, eth_getFilterChanges,
     * eth_getFilterLogs, eth_uninstallFilter) backed by shared state, cache,
     * and stateless upstream reads.
     */
    virtualFilters?: EvmVirtualFiltersConfig;
    getLogsMaxAllowedRange?: number;
    getLogsMaxAllowedAddresses?: number;
    getLogsMaxAllowedTopics?: number;
    getLogsSplitOnError?: boolean;
    getLogsSplitConcurrency?: number;
    /**
     * GetLogsMaxResponseBytes caps the total size of a MERGED eth_getLogs response —
     * the sum of every sub-response a split assembles, not the size of any one piece.
     * Splitting exists to get past an upstream's per-request limits, so once a request
     * is split there is no remaining bound on what the client can make the proxy hold
     * in memory: a range the upstream refuses is halved, fetched concurrently, and
     * merged whole. This is the only bound on that total.
     * Sub-requests are cancelled as soon as the running total crosses the cap, so the
     * in-flight ones do not materialise either, and the client gets
     * ErrGetLogsExceededMaxAllowedResponseSize (HTTP 413) — a distinct code from
     * ErrEndpointRequestTooLarge precisely so it does NOT feed the splitting path that
     * produced the response.
     * Zero (the default) disables the cap and preserves the historical behaviour.
     */
    getLogsMaxResponseBytes?: number;
    /**
     * TraceFilterSplitOnError controls reactive splitting for trace_filter and
     * arbtrace_filter requests when the upstream returns a range-too-large error.
     * Nil disables the feature.
     */
    traceFilterSplitOnError?: boolean;
    /**
     * TraceFilterSplitConcurrency caps in-flight sub-requests when a trace_filter
     * or arbtrace_filter request is split. Zero falls back to 10.
     */
    traceFilterSplitConcurrency?: number;
    /**
     * CallGasCap is the most gas one eth_call may use on this network: eRPC
     * lowers a larger gas to it, as a node lowers it to its own cap. 0
     * (default) takes the highest cap that CallGasCapQuorum of the network's
     * upstreams give (upstreams[].evm.callGasCap, else measured); routing
     * sends a call to those first. A value above it is a promise fewer
     * upstreams keep, so it fails sooner when they are down.
     */
    callGasCap?: number;
    /**
     * CallGasCapQuorum is how many upstreams must give the default CallGasCap:
     * an integer >= 1, or "majority" (floor(N/2)+1 of N). Unset uses
     * DefaultServedTipQuorum (2), so one node's large cap is never promised
     * alone. With fewer upstreams than the quorum, the cap is the one all of
     * them give.
     */
    callGasCapQuorum?: number | 'majority';
    /**
     * EnforceBlockAvailability controls whether the network should enforce per-upstream
     * block availability bounds (upper/lower) for methods by default. Method-level config may override.
     * When nil or true, enforcement is enabled.
     */
    enforceBlockAvailability?: boolean;
    /**
     * MaxRetryableBlockDistance controls the maximum block distance for which an upstream
     * block unavailability error is considered retryable. If the requested block is within
     * this distance from the upstream's latest block, the error is retryable (upstream may catch up).
     * If the distance is larger, the error is not retryable (upstream is too far behind).
     * Default: 128 blocks.
     */
    maxRetryableBlockDistance?: number;
    /**
     * LocalAnswers turns off eRPC's own answer for a method on this network:
     * `{net_peerCount: false}` routes net_peerCount to the upstreams. Every
     * method in LocalAnswerMethods is answered by eRPC unless set false here.
     */
    localAnswers?: {
        [key: string]: boolean;
    };
    /**
     * DynamicBlockTimeDebounceMultiplier scales the EMA-estimated block time to derive
     * the debounce interval for block polling. A value of 0.7 means debounce = 70% of
     * the estimated block time, preferring fresher data at the cost of slightly more
     * polling. Lower values reduce staleness risk; higher values reduce RPC calls.
     * Default: 0.7 (30% under the estimated block time).
     */
    dynamicBlockTimeDebounceMultiplier?: number;
    /**
     * FinalizedDebounceDepthMultiplier sets how stale an upstream's finalized block may
     * get before the state poller fetches it again, as a fraction of the chain's
     * finality depth in time: (latest - finalized) x EMA block time x multiplier. The
     * result applies only when it is longer than the regular debounce. Finalized
     * advances once per finality window, so polling it at the latest-block cadence
     * mostly returns the same number. 0 disables it (finalized uses the regular debounce).
     * Default: 0.05 (refresh about 20 times per finality window).
     */
    finalizedDebounceDepthMultiplier?: number;
    /**
     * BlockUnavailableDelayMultiplier scales the EMA-estimated block time to derive the
     * retry delay when the requested data isn't available yet (ErrUpstreamBlockUnavailable
     * or an empty/missing-data point-lookup). When the dynamic block time is known, the
     * delay is blockTime * this multiplier. Falls back to the static
     * RetryPolicyConfig.EmptyResultDelay when block time is not yet available. Default: 1.0.
     */
    blockUnavailableDelayMultiplier?: number;
    /**
     * IdempotentTransactionBroadcast enables idempotency handling for eth_sendRawTransaction.
     * When enabled (default), "already known" and verified "nonce too low" errors are converted
     * to success responses with the transaction hash. This allows failsafe policies (retry/hedge)
     * to work safely with transaction broadcasting.
     * Set to false to disable this behavior and return raw upstream errors.
     */
    idempotentTransactionBroadcast?: boolean;
    /**
     * EmptyResultConfidence sets how confirmed a concrete numeric block must be for an
     * absent/unverified-empty point-lookup result to be treated as retryable missing-data,
     * versus a truthful "not yet produced/confirmed" empty returned without retrying.
     * Applies when the RetryEmpty directive is on; tags and block-hash lookups never
     * qualify, and it fails open when the head is unknown.
     *   - blockHead (default): retry empties for blocks at/below the latest head; a
     *     block above the head isn't produced yet → return the empty truthfully.
     *   - finalizedBlock: stricter — only retry empties for blocks at/below the
     *     finalized head; an unfinalized block's empty is treated as not-yet-confirmed.
     */
    emptyResultConfidence?: AvailbilityConfidence;
    /**
     * ShortCircuitFutureBlocks returns null for a numbered eth_getBlockByNumber
     * above the highest latest head across every upstream of the network
     * (regardless of selection policy, tier or syncing state), without
     * dispatching it; it never fires while any upstream's head is unknown.
     * Clients that poll the next block by number otherwise walk every routed
     * upstream on each poll.
     * The head is what the state poller and head subscriptions last reported, so
     * a block an upstream produced since then gets null until eRPC sees it: only
     * enable it where heads arrive promptly (e.g. over WebSocket).
     */
    shortCircuitFutureBlocks?: boolean;
    /**
     * SafeBlockSource is an upstream id/tag selector for standard JSON-RPC
     * requests carrying the `safe` block tag. Matching upstreams define and
     * serve `safe`; empty (without an inherited network default) keeps existing
     * provider-defined routing. This does not affect eth_query* or gRPC Query.
     */
    safeBlockSource?: string;
}
/**
 * EvmChainTrackerConfig sizes the window a chain tracker holds.
 */
export interface EvmChainTrackerConfig {
    /**
     * ReorgWindow is the floor of the window in blocks, the window of group
     * trackers, and the deepest reorg a tracker walks and replays (default
     * 32). Raise it for deep-reorg chains (e.g. polygon 256).
     */
    reorgWindow?: number;
    /**
     * MaxBackfill is how much chain time, compared on header timestamps, the
     * network-wide tracker holds for resumable taps (default 5m).
     */
    maxBackfill?: Duration;
}
/**
 * EvmVirtualFiltersConfig configures eRPC-managed virtual EVM filters.
 * When enabled, eRPC manages filter definitions and cursors in SharedStateRegistry
 * (Redis across replicas, in-process map locally) instead of forwarding stateful
 * filter RPCs to a single node. Empty polls short-circuit in memory with zero
 * downstream calls; new blocks are served through the network's normal cache and
 * multi-upstream eth_getLogs / eth_getBlockByNumber pipeline.
 */
export interface EvmVirtualFiltersConfig {
    /**
     * Enabled turns on eRPC-managed virtual filters on this network (default false).
     */
    enabled?: boolean;
    /**
     * Ttl is the sliding idle expiration of a filter cursor in shared state
     * (default 5m, matching go-ethereum).
     */
    ttl?: Duration;
    /**
     * MaxBlockSpan caps how many blocks a single eth_getFilterChanges poll
     * advances in one call (default 1000). A filter that fell further behind
     * catches up smoothly across subsequent polls.
     */
    maxBlockSpan?: number;
    /**
     * ReorgWindow caps how many blocks back eth_getFilterChanges walks when a
     * cursor's recorded block hash diverges from the canonical chain (default
     * matches evm.chainTracker.reorgWindow, 32).
     */
    reorgWindow?: number;
    /**
     * FollowCacheHead clamps virtual filter target heads to the network's
     * head-aware cache connector (CacheHead) while fresh, so steady-state
     * polls stay inside the cache's live window instead of overshooting into
     * upstreams. Nil/true: enabled when a CacheHead exists; false: track the
     * network's served tip directly.
     */
    followCacheHead?: boolean;
}
/**
 * EvmServedTipConfig controls how the network derives the "latest"/"finalized"
 * block it advertises (and enforces) from its upstreams.
 * Both axes use one rule: among the eligible (selection-policy), non-syncing
 * upstreams, only the best voter rank present votes (live, then benched, then
 * static-capped, then benched and static-capped), and the served block is the
 * highest one at least Quorum of those voters already have. The health
 * tracker benches an upstream whose head stopped moving while another kept
 * advancing, until it catches up again. "finalized" never steps back below a
 * block already served, by this instance or (network-wide, through shared
 * state) by another, while a voter here still reports it finalized.
 */
export interface EvmServedTipConfig {
    /**
     * Quorum is how many eligible upstreams must already have a block before it
     * is served: an integer >= 1, or "majority" (floor(N/2)+1 of N). Unset
     * uses DefaultServedTipQuorum (2). A ballot with fewer voters than the
     * quorum serves the block all of them have.
     */
    quorum?: number | 'majority';
    /**
     * GuaranteedMethods lists method name patterns (glob; e.g. "trace_*",
     * "debug_traceBlockByNumber") whose supporting-upstream subset must be able to
     * serve the advertised latest. For a request on a matching method, "latest"
     * resolves against the majority of only the upstreams that support it
     * (membership auto-detected via ShouldHandleMethod — no per-upstream config).
     * Empty means only the global ballot is computed.
     */
    guaranteedMethods?: string[];
    /**
     * GuaranteedFor lists upstream SELECTORS (id or tag glob — the same
     * vocabulary as use-upstream and consensus.requiredParticipants, e.g.
     * "type:internal") whose group must be able to serve the advertised tip.
     * For each selector the tip is clamped down to that group's OWN majority,
     * exactly as GuaranteedMethods clamps to a method's supporting set. The
     * clamp is a group MAJORITY, not a group minimum, so one stuck member
     * cannot pin the network; an empty group constrains nothing.
     */
    guaranteedFor?: string[];
    /**
     * MaxRegressionBlocks is how far below the corroborated LIVE upstream head
     * (the second-highest live head) the finalized pick may fall before it is
     * treated as a poisoned ballot rather than as reality. While a pick is
     * below that bound the network keeps serving its last corroborated pick
     * (in-process, for at most one minute, then it fails open and serves the
     * pick as computed). 0 uses DefaultToleratedBlockHeadRollback (1024) - the
     * same rollback tolerance the state poller and health tracker apply to a
     * retreating head - widened to twice the lane's typical finality step
     * (the lower median of its last eight finalized advances), so a chain
     * that finalizes in larger batches does not hold when one voter lags a
     * batch. -1 disables the regression guard entirely; no other negative
     * value is accepted.
     */
    maxRegressionBlocks?: number;
    /**
     * FollowCacheHead lowers the "latest" a network-wide read takes to the
     * cache's newest block while the cache would serve it, and keeps its
     * "finalized" at or below it: the newest block of the first realtime
     * cache policy, with a TTL, on a head-aware connector (the grpc driver)
     * that serves eth_getBlockByNumber("latest") for this network, as long as
     * that policy's realtime TTL admits its age. eth_blockNumber, latest
     * blocks and tag interpolation then name a block the cache already holds,
     * so follow-up reads of it hit the cache. Older or unknown: reads take
     * the chain tracker's head. It never raises latest, and holds it at the
     * value last served for at most one TTL rather than step back. The chain
     * tracker, its pins and reorg handling, and every stream (newHeads, gRPC,
     * taps) never see it.
     */
    followCacheHead?: boolean;
}
/**
 * EvmIntegrityConfig is deprecated. Use DirectiveDefaultsConfig for validation settings.
 */
export interface EvmIntegrityConfig {
    /**
     * @deprecated: use DirectiveDefaults.EnforceHighestBlock
     */
    enforceHighestBlock?: boolean;
    /**
     * @deprecated: use DirectiveDefaults.EnforceGetLogsBlockRange
     */
    enforceGetLogsBlockRange?: boolean;
    /**
     * @deprecated: use DirectiveDefaults.EnforceNonNullTaggedBlocks
     */
    enforceNonNullTaggedBlocks?: boolean;
}
/**
 * EvalScope picks the grain at which the selection policy evaluates AND
 * at which the health tracker stores per-upstream metrics. One knob
 * covers what `evalPerMethod` + `evalPerFinality` used to cover as two
 * bools — and pulls the tracker's metric grain in lockstep so a
 * predicate like `errorRateAbove(0.5)` in a (method, finality)-grained
 * slot sees genuinely (method, finality)-specific error rate, not the
 * per-method aggregate.
 * Values are kebab-case strings so they round-trip through YAML / JSON
 * / Go enum literals cleanly. The TS SDK exports the same names in
 * CAPITAL_SNAKE_CASE with these same string values, so `evalScope:
 * NETWORK` in a TS config and `evalScope: network` in a YAML config
 * produce identical Go state.
 */
export type EvalScope = string;
/**
 * EvalScopeNetwork — single slot per network. Methods + finalities
 * share. Default. Lowest cardinality + lowest tracker memory.
 */
export declare const EvalScopeNetwork: EvalScope;
/**
 * EvalScopeNetworkMethod — slot per (network, method). Finalities
 * share. Useful when one upstream is fast on `eth_call` but slow on
 * `trace_filter`.
 */
export declare const EvalScopeNetworkMethod: EvalScope;
/**
 * EvalScopeNetworkFinality — slot per (network, finality). Methods
 * share. Useful when realtime reads weight freshness differently
 * from finalized reads.
 */
export declare const EvalScopeNetworkFinality: EvalScope;
/**
 * EvalScopeNetworkMethodFinality — slot per (network, method,
 * finality). Most granular routing. Cardinality scales linearly;
 * each slot's ticker only spins up after the first request for
 * that bucket lands.
 */
export declare const EvalScopeNetworkMethodFinality: EvalScope;
/**
 * SelectionPolicyConfig declares the per-network upstream selection policy.
 * The eval function is JavaScript that receives `upstreams` and `ctx` and
 * returns the ordered list of upstreams that should serve traffic for the
 * network/method scope. The chainable std-lib (see internal/policy/stdlib)
 * provides the building blocks (sortByScore, removeByLag, stickyPrimary,
 * probeExcluded, etc.) — see specs/selection-policy/feature.md.
 */
export interface SelectionPolicyConfig {
    evalInterval?: Duration;
    /**
     * EvalScope picks the slot grain — and the matching tracker grain
     * (see `EvalScope` doc). Default `network` (one slot per network).
     * Tighter scopes let predicates like `errorRateAbove(0.5)` see
     * genuinely (method, finality)-specific health.
     */
    evalScope?: EvalScope | "network" | "network-method" | "network-finality" | "network-method-finality";
    /**
     * EvalPerBoundary scopes selection-policy evaluation by block-availability
     * "lane" — the set of upstreams whose configured block range can actually
     * serve the request's block. Unlike EvalPerMethod / EvalPerFinality this is
     * deliberately NOT folded into EvalScope: it must not change the
     * health-tracker grain (boundary is a decision/pool axis, not a metrics
     * axis), so the engine reads it directly as an orthogonal slot dimension.
     * When on, a request whose block excludes some upstream is evaluated
     * against a lane-scoped pool — an upstream that cannot serve the range is
     * absent from the pool (a capability fact), distinct from the policy's
     * soft health-based deprioritization. Default off. Pointer-typed so a
     * future SetDefaults can distinguish "absent" from "explicitly false".
     */
    evalPerBoundary?: boolean;
    evalTimeout?: Duration;
    /**
     * EvalFunc is the per-tick evaluation function. In YAML it's a JS
     * source string; in TS configs it's a real arrow function compiled
     * into `CompiledProgram` at config load.
     * Signature: `(upstreams, ctx) => Upstream[]`.
     * See specs/selection-policy/feature.md for the stdlib reference.
     */
    evalFunc?: SelectionPolicyEvalFunction | string;
}
/**
 * LegacySelectionPolicyFields mirrors the deprecated keys that used to
 * live on SelectionPolicyConfig. None survive translation.
 */
export interface LegacySelectionPolicyFields {
    evalFunction?: string;
    resampleExcluded?: boolean;
    resampleInterval?: Duration;
    resampleCount?: number;
}
export type AuthType = string;
export declare const AuthTypeSecret: AuthType;
export declare const AuthTypeDatabase: AuthType;
export declare const AuthTypeJwt: AuthType;
export declare const AuthTypeSiwe: AuthType;
export declare const AuthTypeNetwork: AuthType;
export interface AuthConfig {
    strategies: TsAuthStrategyConfig[];
}
export interface AuthStrategyConfig {
    /**
     * Name identifies this strategy for operator logic that keys on which
     * strategy authenticated the caller (e.g. consensus.customPolicy evals
     * compare ctx.user.auth). Optional; unnamed strategies stamp "" on the
     * user. Never accepted from client-controlled input — only this config
     * field (feature §4.3).
     */
    name?: string;
    ignoreMethods?: string[];
    allowMethods?: string[];
    rateLimitBudget?: string;
    /**
     * AllowClientDirectives, if set, overrides the project-level
     * `allowClientDirectives` pattern for users authenticated by THIS strategy.
     * Same wildcard syntax as the project-level field ("*" = all, "" = none).
     * Client directives (`X-ERPC-*` headers) are powerful per-request overrides —
     * e.g. pinning an upstream bypasses the selection policy, and skipping the
     * cache multiplies upstream load — so operators exposing erpc directly to
     * untrusted callers typically deny them project-wide and re-enable them only
     * for trusted strategies:
     * 	allowClientDirectives: ""      # project default: nobody
     * 	auth.strategies[0].allowClientDirectives: "*"   # this strategy: everything
     * Left unset the caller inherits the project-level pattern, so existing
     * configs are unaffected. The capability is attached to the user by the
     * strategy that authenticated them, which means it can never be granted by
     * `trustUserIdHeader` (that path sets only Id — see
     * NormalizedRequest.SetUserFromTrustedHeader).
     */
    allowClientDirectives?: string;
    type: TsAuthType;
    network?: NetworkStrategyConfig;
    secret?: SecretStrategyConfig;
    database?: DatabaseStrategyConfig;
    jwt?: JwtStrategyConfig;
    siwe?: SiweStrategyConfig;
}
export interface SecretStrategyConfig {
    id: string;
    value: string;
    /**
     * RateLimitBudget, if set, is applied to the authenticated user from this strategy
     */
    rateLimitBudget?: string;
}
export interface DatabaseStrategyConfig {
    connector?: ConnectorConfig;
    cache?: DatabaseStrategyCacheConfig;
    retry?: DatabaseRetryConfig;
    failOpen?: DatabaseFailOpenConfig;
    maxWait?: Duration;
}
export interface DatabaseStrategyCacheConfig {
    ttl?: number;
    maxSize?: number;
    maxCost?: number;
    numCounters?: number;
}
export interface DatabaseRetryConfig {
    maxAttempts?: number;
    baseBackoff?: Duration;
}
export interface DatabaseFailOpenConfig {
    enabled: boolean;
    userId?: string;
    rateLimitBudget?: string;
}
export interface JwtStrategyConfig {
    allowedIssuers: string[];
    allowedAudiences: string[];
    allowedAlgorithms: string[];
    requiredClaims: string[];
    claimMatchers?: {
        [key: string]: string[];
    };
    verificationKeys?: {
        [key: string]: string;
    };
    verificationJwksUrl?: string;
    verificationJwksRefreshInterval?: Duration;
    /**
     * Skipping TLS verification is an explicit operator opt-in for the JWKS
     * fetch, not a hardcoded bypass.
     */
    verificationJwksTlsInsecureSkipVerify?: boolean;
    /**
     * RateLimitBudgetClaimName is the JWT claim name that, if present,
     * will be used to set the per-user RateLimitBudget override.
     * Defaults to "rlm".
     */
    rateLimitBudgetClaimName?: string;
}
export interface SiweStrategyConfig {
    allowedDomains: string[];
    /**
     * RateLimitBudget, if set, is applied to the authenticated user
     */
    rateLimitBudget?: string;
}
export interface NetworkStrategyConfig {
    allowedIPs: string[];
    allowedCIDRs: string[];
    allowLocalhost: boolean;
    trustedProxies: string[];
    /**
     * RateLimitBudget, if set, is applied to the authenticated user (client IP)
     */
    rateLimitBudget?: string;
    ipAsUser?: boolean;
}
export type LabelMode = string;
export declare const ErrorLabelModeVerbose: LabelMode;
export declare const ErrorLabelModeCompact: LabelMode;
export interface MetricsConfig {
    enabled?: boolean;
    listenV4?: boolean;
    hostV4?: string;
    listenV6?: boolean;
    hostV6?: string;
    port?: number;
    errorLabelMode?: LabelMode;
    histogramBuckets?: string;
    /**
     * Customizations is the single knob for shaping /metrics: which metric
     * families are exposed at all, which of their labels survive, and which
     * buckets a histogram uses. Entries are applied by specificity rather than
     * by list order — see MetricsCustomizationConfig.
     * 	metrics:
     * 	  customizations:
     * 	    - subject: "consensus_*"
     * 	      action: drop
     * 	    - subject: upstream_request_total
     * 	      labels:
     * 	        - subject: "agent_*"
     * 	          action: drop
     * 	        - subject: agent_name
     * 	          action: keep
     * 	    - subject: network_request_duration_seconds
     * 	      buckets: [0.05, 0.5, 5]
     */
    customizations?: (MetricsCustomizationConfig | undefined)[];
    /**
     * Deprecated: use Customizations with a `labels` list. Kept working so
     * existing configs keep loading; it is desugared onto the same rules as an
     * every-histogram label drop.
     */
    histogramDropLabels?: string[];
    /**
     * Deprecated: use Customizations with an exact `subject` and a `labels` list
     * keeping what this metric needs.
     */
    histogramLabelOverrides?: {
        [key: string]: string[];
    };
    /**
     * Deprecated: use Customizations with a `labels` list. Kept working so
     * existing configs keep loading; it is desugared onto the same rules as an
     * every-counter label drop.
     */
    counterDropLabels?: string[];
    /**
     * Deprecated: use Customizations with an exact `subject` and a `labels` list
     * keeping what this metric needs.
     */
    counterLabelOverrides?: {
        [key: string]: string[];
    };
    /**
     * CounterIdleEvictionAfter bounds /metrics cardinality for hot-path
     * counters whose label-sets are keyed by caller-controlled inputs
     * (method, user, agentName, ...). Counter series idle for at least this
     * duration are evicted from the Prometheus registry (DeleteLabelValues)
     * by the health tracker's idle sweep; a series that becomes active again
     * restarts at zero — the same semantics rate()/increase() consumers
     * already handle across process restarts. Defaults to 24h (conservative:
     * only clearly-dead label combinations are released). Set to 0 to
     * disable eviction entirely.
     */
    counterIdleEvictionAfter?: Duration;
}
/**
 * MetricCustomizationAction is what a customization entry does to what it
 * selects.
 */
export type MetricCustomizationAction = string;
export declare const MetricActionKeep: MetricCustomizationAction;
export declare const MetricActionDrop: MetricCustomizationAction;
/**
 * MetricsCustomizationConfig is one entry of metrics.customizations: a subject
 * selecting metric families, and what to do with them.
 * Overlapping subjects resolve by specificity, not by list order: an exact
 * family name beats a prefix, a longer prefix beats a shorter one, and equally
 * specific subjects break to the one written later. So "drop consensus_*, keep
 * consensus_duration_seconds" means the same thing whichever order it is written
 * in.
 */
export interface MetricsCustomizationConfig {
    /**
     * Subject selects metric families: an exact name ("upstream_request_total"),
     * a prefix ending in "*" ("consensus_*"), or "*" for every family. The
     * "erpc_" namespace prefix is optional. The Go runtime, process and promhttp
     * collectors are named in full ("go_goroutines") and are subject to the same
     * rules, so `subject: "*", action: drop` drops them too.
     */
    subject: string;
    /**
     * Action drops the matched families from /metrics, or keeps them against a
     * broader drop. Omit it to leave exposure alone and only customize labels or
     * buckets.
     * A dropped eRPC family is never registered, so it costs no series and no
     * collection time — but that makes it a startup decision, undone only by a
     * restart. Stock collectors are registered outside eRPC and so are filtered
     * out of the scrape response instead, which shrinks the page without saving
     * collection.
     */
    action?: 'keep' | 'drop';
    /**
     * Labels projects the matched families' label sets. Same precedence rules as
     * Subject, applied to label names: `agent_*: drop` then `agent_name: keep`
     * drops the group and spares the one label.
     * Dropping a label collapses every series that differed only in it. Counter
     * sums stay correct, but the dimension stops being queryable — check what
     * reads it (billing or attribution pipelines, dashboards) first. Gauges have
     * no projection, because collapsing gauge series would report whichever
     * writer wrote last rather than a coarser number.
     */
    labels?: (MetricLabelCustomizationConfig | undefined)[];
    /**
     * Buckets replaces the bucket boundaries of the matched histograms,
     * overriding both metrics.histogramBuckets and what the metric declares in
     * code. Must be strictly increasing.
     */
    buckets?: number[];
}
/**
 * MetricLabelCustomizationConfig keeps or drops one label, or a "*"-terminated
 * group of them, on the families its parent customization matched.
 */
export interface MetricLabelCustomizationConfig {
    subject: string;
    action: 'keep' | 'drop';
    /**
     * When applies the rule only to series whose value of each named label is
     * one of the listed values, e.g. `{category: [eth_call], network: [evm-a]}`.
     * Values are matched exactly against the label's full value, before any
     * rule drops it, so a key may name a dropped label. A label some series keep
     * stays on the family; series that drop it carry it as "" and collapse
     * together as an unconditional drop collapses them.
     */
    when?: {
        [key: string]: string[];
    };
}
/**
 * RateLimitStoreConfig defines where rate limit counters are stored
 */
export interface RateLimitStoreConfig {
    driver: string;
    redis?: RedisConnectorConfig;
    cacheKeyPrefix?: string;
    nearLimitRatio?: number;
    /**
     * OnFailure decides a request the redis store could not: not connected,
     * erroring, slower than redis.getTimeout, or at its in-flight cap.
     */
    onFailure?: RateLimitStoreFailureMode;
    /**
     * LocalLimitFactor scales every maxCount for the in-process limiter that
     * onFailure: local decides with. It counts this replica only, so set it
     * near 1/replicas. Required for local; must be > 0 and <= 1.
     */
    localLimitFactor?: number;
}
/**
 * RateLimitStoreFailureMode is what a redis-backed budget does with a request
 * its store could not decide.
 */
export type RateLimitStoreFailureMode = string;
/**
 * RateLimitStoreFailureAllow (default) admits the request.
 */
export declare const RateLimitStoreFailureAllow: RateLimitStoreFailureMode;
/**
 * RateLimitStoreFailureDeny rejects the request as rate limited.
 */
export declare const RateLimitStoreFailureDeny: RateLimitStoreFailureMode;
/**
 * RateLimitStoreFailureLocal decides it with an in-process limiter that
 * counts every request, at maxCount × localLimitFactor.
 */
export declare const RateLimitStoreFailureLocal: RateLimitStoreFailureMode;
/**
 * IntegrityHeaderModeOff ignores per-request integrity headers entirely.
 */
export declare const IntegrityHeaderModeOff = "off";
/**
 * IntegrityHeaderModeProfiles lets a request select only a named profile.
 */
export declare const IntegrityHeaderModeProfiles = "profiles";
/**
 * IntegrityHeaderModeFull lets a request set a level / per-check overrides.
 */
export declare const IntegrityHeaderModeFull = "full";
/**
 * IntegritySettings is the reusable body of an integrity configuration: the
 * front-door level plus the axes (checks / budget) and the per-finality
 * verdict. The top-level/per-network blocks and every named profile share this
 * shape — only IntegrityConfig adds the header surface and profiles on top.
 */
export interface IntegritySettings {
    /**
     * Level is the front-door preset: off | intrinsic | corroborated | authoritative.
     */
    level?: string;
    /**
     * Checks overrides individual checks by their catalog id (enable/disable,
     * params, per-check failure mode).
     */
    checks?: {
        [key: string]: IntegrityCheckConfig | undefined;
    };
    /**
     * Budget caps the canonical force-fetches the authoritative tier issues.
     */
    budget?: IntegrityBudgetConfig;
    /**
     * AutoCorrectWhenPossible controls whether a violation triggers a hunt for a
     * validated replacement (retry/hedge against other upstreams) BEFORE the
     * InvalidBehavior verdict applies. Default TRUE (nil = true). The two knobs
     * are orthogonal on purpose:
     *   autoCorrectWhenPossible | invalidBehavior | on violation
     *   ------------------------+-----------------+---------------------------------
     *   true                    | recordOnly      | seek replacement; serve it if one
     *                           |                 | validates; exhausted -> serve the
     *                           |                 | flagged ORIGINAL (never an error)
     *   true                    | hardReject      | seek replacement; exhausted -> error
     *   false                   | recordOnly      | serve original immediately + record
     *   false                   | hardReject      | fail immediately, no alternates
     */
    autoCorrectWhenPossible?: boolean;
    /**
     * InvalidBehavior is the per-finality verdict for reorg-sensitive checks,
     * where invalid data is ambiguously a node bug or a reorg: recordOnly |
     * hardReject | off. Deterministic checks ignore it and always hardReject
     * (override per check via checks.<id>.onFailure).
     */
    invalidBehavior?: IntegrityInvalidBehaviorConfig;
    /**
     * ObserveOnly runs every enabled check but never lets a verdict touch the
     * response: violations that WOULD have been rejected are recorded with the
     * outcome "would_reject" and served anyway. This is the safe way to enable
     * integrity on a network for the first time — it reveals both bad upstream
     * data AND the module's own gaps on that chain at zero request risk, and
     * the would_reject rate is exactly the client-facing cost enforcement
     * would incur.
     * It is ABSOLUTE and overrides everything else, including a per-check
     * onFailure: reject and invalidBehavior — so a future release adding a new
     * check cannot start rejecting on an observe-only network. Deterministic
     * checks are covered too, which invalidBehavior alone cannot do (they
     * ignore it by design).
     */
    observeOnly?: boolean;
    /**
     * StateProbe proves, per upstream, that the node actually holds the state
     * trie it claims: on each new followed block, probe every upstream with an
     * execution-context call (and eth_getProof where supported) verified
     * against the follower's verified header, and advance that upstream's
     * state-proven head only on success. The probes PUBLISH evidence, they
     * never route: proofs feed the state-proven telemetry, and a sustained
     * streak of wrong-height answers is recorded as upstream misbehavior on
     * the health tracker — the same ledger consensus disputes and integrity
     * rejects feed — for the selection policy to act on (e.g. the
     * misbehaviorRateAbove predicate); absence of proof has no effect at all,
     * and ObserveOnly suppresses the misbehavior recording like every other
     * integrity effect. These pinned probes require follow to be enabled
     * (the verified header is the trust anchor). Off by default. On, it also
     * runs, from the network's first client request, the "latest" tag-state
     * probe behind the tag-state gate, with or without follow; off, no probe
     * runs and that gate skips no upstream.
     */
    stateProbe?: IntegrityStateProbeConfig;
    /**
     * Follow opens one integrity follow tap per chain tracker at the
     * network's first client request: it holds demand at its interval's
     * pace, so source polls run while clients are quiet, and it drives the
     * state prober on each new head. Off by default.
     */
    follow?: IntegrityFollowConfig;
    /**
     * MisbehaviorsDestination durably archives every integrity catch (reject or
     * soft-flag) as a JSONL record — same file/S3 destination shape as the
     * consensus policy's misbehaviorsDestination. Catches are rare, so the
     * volume is low; the archive is the forensic record metrics can't carry.
     */
    misbehaviorsDestination?: MisbehaviorsDestinationConfig;
}
/**
 * DefaultIntegrityFollowInterval is the follow tap's pace when its config
 * sets none.
 */
export declare const DefaultIntegrityFollowInterval: typeof any;
/**
 * IntegrityFollowConfig configures the integrity follow tap.
 */
export interface IntegrityFollowConfig {
    /**
     * Enabled opens the follow tap for this network. Default false.
     */
    enabled?: boolean;
    /**
     * Interval is the pace the follow tap needs heads at (default 1s): while
     * it is a network's only newHeads demand, the tracker asks upstreams for
     * newer heads no more often than this.
     */
    interval?: Duration;
}
/**
 * IntegrityStateProbeConfig configures the per-upstream state-trie probes.
 */
export interface IntegrityStateProbeConfig {
    /**
     * Enabled turns the probes on. Default false.
     */
    enabled?: boolean;
    /**
     * Interval is the minimum time between probes of the same upstream
     * (default 2s) — a bound on probe cost, not a schedule; probes fire on
     * followed-block arrival.
     */
    interval?: Duration;
}
/**
 * IntegrityConfig is an IntegritySettings plus the per-request header-control
 * surface and the named profiles a request may select. It lives at the project
 * level (applies to all networks) and the network level (overrides).
 */
export interface IntegrityConfig {
    integritysettings: IntegritySettings;
    /**
     * HeaderMode controls whether/how per-request X-ERPC-Integrity headers may
     * adjust integrity: off | profiles | full. Defaults to off.
     */
    headerMode?: string;
    /**
     * Profiles are named settings an operator defines; a request may select one
     * by name via header when HeaderMode permits.
     */
    profiles?: {
        [key: string]: IntegritySettings | undefined;
    };
    /**
     * TrustUnverifiedEmptyBlockHeaders opts an opaque-header chain (where no
     * header format has reproduced any block hash, e.g. Flow EVM) into
     * accepting empty block-collection arrays (eth_getBlockReceipts,
     * debug_traceBlockByNumber, arbtrace_block) on pinned
     * transactionsRoot == EmptyTrieRoot and gasUsed == 0 alone. Lives on
     * IntegrityConfig (not IntegritySettings) so per-request profiles cannot
     * mix strict and lenient callers across multiplexing and cache; ignored
     * once any header on the network verifies. Default false.
     */
    trustUnverifiedEmptyBlockHeaders?: boolean;
}
/**
 * IntegrityCheckConfig overrides a single check by its catalog id.
 */
export interface IntegrityCheckConfig {
    /**
     * Enabled forces the check on/off; nil leaves the level's decision intact.
     */
    enabled?: boolean;
    /**
     * Params are check-specific knobs (e.g. bloom equality-vs-superset).
     */
    params?: {
        [key: string]: string;
    };
    /**
     * OnFailure overrides this check's failure mode: recordOnly | hardReject.
     */
    onFailure?: string;
}
/**
 * IntegrityBudgetConfig caps the authoritative tier's canonical fetches.
 */
export interface IntegrityBudgetConfig {
    maxPerSecond?: number;
    maxConcurrent?: number;
}
/**
 * IntegrityInvalidBehaviorConfig is the per-finality verdict for reorg-sensitive
 * checks: recordOnly | hardReject | off, split by whether the response's block
 * is finalized. The verdict describes what happens when no valid answer is
 * obtainable; whether a replacement is sought first is AutoCorrectWhenPossible.
 */
export interface IntegrityInvalidBehaviorConfig {
    finalized?: string;
    unfinalized?: string;
}
export type DataFinalityState = number;
/**
 * Finalized gets 0 intentionally so that when user has not specified finality,
 * it defaults to finalized, which is safest sane default for caching.
 * This attribute will be calculated based on extracted block number (from request and/or response)
 * and comparing to the upstream (one that returned the response) 'finalized' block (fetch via evm state poller).
 */
export declare const DataFinalityStateFinalized: DataFinalityState;
/**
 * When we CAN determine the block number, and it's after the upstream 'finalized' block, we consider the data unfinalized.
 */
export declare const DataFinalityStateUnfinalized: DataFinalityState;
/**
 * Certain methods points are meant to be realtime and updated with every new block (e.g. eth_gasPrice).
 * These can be cached with short TTLs to improve performance.
 */
export declare const DataFinalityStateRealtime: DataFinalityState;
/**
 * When we CANNOT determine the block number (e.g some trace by hash calls), we consider the data unknown.
 * Most often it is safe to cache this data for longer as they're access when block hash is provided directly.
 */
export declare const DataFinalityStateUnknown: DataFinalityState;
/**
 * DataFinalityStateAll is the internal wildcard sentinel used by the
 * health tracker to key its cross-finality aggregate rollups. NOT a
 * valid user-facing finality — never set on a request, never returned
 * from `Finality()`. Lives here so the tracker (health/) and the
 * policy engine (internal/policy/) can both reference it without a
 * cycle. Negative-valued so it sorts before any real finality bucket
 * and doesn't collide with the iota-based enum values.
 */
export declare const DataFinalityStateAll: DataFinalityState;
export type CacheEmptyBehavior = number;
export declare const CacheEmptyBehaviorIgnore: CacheEmptyBehavior;
export declare const CacheEmptyBehaviorAllow: CacheEmptyBehavior;
export declare const CacheEmptyBehaviorOnly: CacheEmptyBehavior;
/**
 * CachePolicyAppliesTo controls whether a cache policy applies to get, set, or both operations.
 */
export type CachePolicyAppliesTo = string;
export declare const CachePolicyAppliesToBoth: CachePolicyAppliesTo;
export declare const CachePolicyAppliesToGet: CachePolicyAppliesTo;
export declare const CachePolicyAppliesToSet: CachePolicyAppliesTo;
/**
 * JsonRpcErrorExtractor allows callers to inject architecture-specific
 * JSON-RPC error normalization logic into HTTP clients without creating
 * package import cycles.
 */
export type JsonRpcErrorExtractor = any;
/**
 * JsonRpcErrorExtractorFunc is an adapter to allow normal functions to be used
 * as JsonRpcErrorExtractor implementations.
 * Similar to http.HandlerFunc style adapters.
 */
export type JsonRpcErrorExtractorFunc = any;
/**
 * EvmRoutableUpstreamsProvider is the optional surface a network exposes its
 * routable upstreams through: the selection policy's eligible set in routing
 * order, narrowed to the request's use-upstream selector. Asserted narrowly,
 * like EvmStateProvenWriter, so EvmNetwork implementations need not change.
 */
export type EvmRoutableUpstreamsProvider = any;
/**
 * UpstreamAttemptOutcome enumerates the possible per-attempt outcomes
 * recorded against an upstream. The set is closed: every attempt ends
 * in exactly one of these.
 */
export type UpstreamAttemptOutcome = string;
export declare const UpstreamOutcomeSuccess: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeEmpty: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeTransportError: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeServerError: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeClientError: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeRateLimited: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeMissingData: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeExecRevert: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeBlockUnavailable: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeBreakerOpen: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeCancelled: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeTimeout: UpstreamAttemptOutcome;
export declare const UpstreamOutcomeSkipped: UpstreamAttemptOutcome;
/**
 * The upstream answered that it does not serve this method or feature
 * (ErrEndpointUnsupported). It is not a server fault: the breaker ignores it.
 */
export declare const UpstreamOutcomeUnsupported: UpstreamAttemptOutcome;
/**
 * UpstreamSelectionReason describes WHY a particular upstream was
 * selected for a given attempt. Operators use this to debug skew in
 * upstream-pick distribution (e.g. why is one upstream getting all
 * the hedge fan-out?).
 */
export type UpstreamSelectionReason = string;
export declare const SelectionReasonPrimary: UpstreamSelectionReason;
export declare const SelectionReasonRetry: UpstreamSelectionReason;
export declare const SelectionReasonHedge: UpstreamSelectionReason;
export declare const SelectionReasonConsensusSlot: UpstreamSelectionReason;
export declare const SelectionReasonSweep: UpstreamSelectionReason;
/**
 * UpstreamAttempt is one (upstream, attempt) record. The executors
 * append these as participants come and go so operators can answer
 * "which upstreams were involved in this request, why were they
 * chosen, and what happened to them?" without parsing trace data.
 * Won is flipped to true by the executor when this attempt's response
 * contributed to the final response returned to the client. For a
 * non-consensus request that's exactly one attempt (the winning one);
 * for consensus it's every participant whose vote landed in the
 * winning agreement group.
 */
export interface UpstreamAttempt {
    upstreamid: string;
    vendorname: string;
    startedat: any;
    duration: number;
    outcome: UpstreamAttemptOutcome;
    reason: UpstreamSelectionReason;
    ishedge: boolean;
    isretry: boolean;
    won: boolean;
    attemptidx: number;
    errorcode: string;
    errordetail: string;
    /**
     * CreditUnits is the vendor credit-unit cost this attempt accrued
     * (the upstream's resolved table — vendor defaults merged with config
     * overrides; vendors with no table default to a flat 1 credit per
     * request). 0 when the attempt provably never dialed the vendor
     * (skipped / breaker-open) or the vendor was opted out ("*": 0).
     */
    creditunits: number;
}
/**
 * ExecState centralizes the per-request execution counters and the
 * per-upstream attempt log. Created lazily on first access via
 * (*NormalizedRequest).ExecState().
 * All counters are atomic; the struct itself is safe for concurrent use.
 * Counter model — every executor increments its OWN scope only.
 * Snapshot derives the totals so "forgot to increment the total" is
 * impossible by construction. The derivation is NOT a flat sum because
 * the scopes are nested: each network rotation triggers exactly one
 * upstream invocation chain, so summing both would double-count
 * physical attempts.
 * 	total Attempts = UpstreamAttempts + CacheAttempts
 * 	    (every physical call is counted at the deepest scope that
 * 	    actually performed it — upstreams for HTTP, cache for connector
 * 	    reads. NetworkAttempts is a separate rotation-count signal,
 * 	    exposed as its own counter but NOT summed into the total.)
 * 	total Retries = sum of UpstreamRetries + NetworkRetries + CacheRetries
 * 	total Hedges  = sum of UpstreamHedges  + NetworkHedges  + CacheHedges
 * 	    (retries and hedges ARE different events at each scope — an
 * 	    upstream-scope retry retries the SAME upstream, a network-scope
 * 	    retry rotates to a NEW upstream. Summing is correct.)
 * Scope semantics:
 *   - UpstreamAttempts: physical Forward calls to a single upstream's
 *     transport (primary + retries + hedges within one upstream).
 *   - NetworkAttempts: rotations across upstreams driven by the
 *     network executor's retry / hedge / consensus loop. Each rotation
 *     triggers one upstream invocation chain. Not summed into total.
 *   - CacheAttempts: cache-connector reads/writes including
 *     within-connector retries and hedges.
 */
export interface ExecState {
    /**
     * Per-scope counters. Each executor owns its OWN counter set and
     * MUST NOT touch another scope's counters.
     */
    upstreamattempts: any;
    upstreamretries: any;
    upstreamhedges: any;
    networkattempts: any;
    networkretries: any;
    networkhedges: any;
    cacheattempts: any;
    cacheretries: any;
    cachehedges: any;
    /**
     * ConsensusSlots counts how many consensus participants ran.
     */
    consensusslots: any;
    /**
     * ConsensusDisputes counts dispute events.
     */
    consensusdisputes: any;
    /**
     * ConsensusLowParticipants counts low-participant events.
     */
    consensuslowparticipants: any;
    startedat: any;
}
/**
 * ExecStateSnapshot is a plain-int view of ExecState for log/span
 * labeling — captured at a point in time. Total Attempts/Retries/Hedges
 * are derived as the sum of per-scope counters at snapshot time.
 */
export interface ExecStateSnapshot {
    /**
     * Totals (derived: Upstream + Network + Cache).
     */
    attempts: number;
    retries: number;
    hedges: number;
    /**
     * Per-scope counters (each executor's own bookkeeping).
     */
    upstreamattempts: number;
    upstreamretries: number;
    upstreamhedges: number;
    networkattempts: number;
    networkretries: number;
    networkhedges: number;
    cacheattempts: number;
    cacheretries: number;
    cachehedges: number;
    consensusslots: number;
    consensusdisputes: number;
    consensuslowparticipants: number;
    consensuspolicy: string;
    startedat: any;
}
/**
 * HistoryEvidence is what an architecture tells the consensus history waivers
 * (waiveAgreementOnEmptyOutsideRetention, waiveAgreementOnMissingData) about
 * where data sits on its chain. A block is the chain's height unit: an EVM
 * block number, an SVM slot. Every method fails closed: it answers 0, false or
 * "" when it cannot tell, and the waiver then holds the quota.
 */
export type HistoryEvidence = any;
/**
 * MeshConfig enables the opt-in generic peer-to-peer mesh across eRPC instances.
 * Discovery (static, dns, kubernetes), transport (direct HTTP/2 or redis fallback),
 * and domain pipelines (chain tracker, state pollers, health hints) are decoupled.
 */
export interface MeshConfig {
    enabled?: boolean;
    instanceId?: string;
    region?: string;
    zone?: string;
    listen?: string;
    advertise?: string;
    followerOnly?: boolean;
    auth?: MeshAuthConfig;
    tls?: TLSConfig;
    discovery?: MeshDiscoveryConfig;
    transport?: MeshTransportConfig;
    pipelines?: MeshPipelinesConfig;
}
export interface MeshAuthConfig {
    token?: string;
}
export interface MeshDiscoveryConfig {
    driver?: string;
    refreshInterval?: Duration;
    static?: MeshStaticDiscovery;
    dns?: MeshDNSDiscovery;
    kubernetes?: MeshKubernetesDiscovery;
}
export interface MeshStaticDiscovery {
    peers?: (MeshStaticPeer | undefined)[];
}
export interface MeshStaticPeer {
    id?: string;
    addr?: string;
    region?: string;
    zone?: string;
}
export interface MeshDNSDiscovery {
    hostname?: string;
    port?: number;
    recordType?: string;
}
export interface MeshKubernetesDiscovery {
    apiServer?: string;
    namespace?: string;
    service?: string;
    labelSelector?: string;
    portName?: string;
    port?: number;
}
export interface MeshTransportConfig {
    driver?: string;
    direct?: MeshDirectTransportConfig;
    redis?: MeshRedisTransportConfig;
}
export interface MeshDirectTransportConfig {
    requestTimeout?: Duration;
    crossRegionTimeout?: Duration;
    pushTimeout?: Duration;
    maxPushBytes?: number;
    maxStoreBytes?: number;
    directFanoutLimit?: number;
    gossipFanout?: number;
    circuitBreakerThreshold?: number;
    circuitBreakerCooldown?: Duration;
}
export interface MeshRedisTransportConfig {
    keyPrefix?: string;
    requestTimeout?: Duration;
    connector?: ConnectorConfig;
}
export interface MeshPipelinesConfig {
    chainTracker?: MeshChainTrackerPipelineConfig;
    statePollers?: MeshStatePollersPipelineConfig;
    healthHints?: MeshHealthHintsPipelineConfig;
}
export interface MeshChainTrackerPipelineConfig {
    enabled?: boolean;
    observeOnly?: boolean;
    serveHeldAnswers?: boolean;
    scope?: string;
    receiptsTtl?: Duration;
}
export interface MeshStatePollersPipelineConfig {
    enabled?: boolean;
    observeOnly?: boolean;
    evmLatest?: boolean;
    evmFinalized?: boolean;
    evmFinalizedObserveOnly?: boolean;
    svmSlots?: boolean;
    svmSlotsObserveOnly?: boolean;
    demandHeartbeats?: boolean;
    leaseTtl?: Duration;
    fallbackAfter?: Duration;
}
export interface MeshHealthHintsPipelineConfig {
    enabled?: boolean;
    observeOnly?: boolean;
    publishInterval?: Duration;
    cordonTtl?: Duration;
    rangeLimitTtl?: Duration;
    minPeerQuorum?: number;
}
export type NetworkArchitecture = string;
export declare const ArchitectureEvm: NetworkArchitecture;
export declare const ArchitectureSvm: NetworkArchitecture;
export type Network = any;
/**
 * RateLimitBudgetResolver is an optional interface implemented by networks
 * backed by a rate-limiter registry so architecture hooks can inspect
 * budget-scoped request policies (such as getLogsMaxAllowedRange) in O(1)
 * without importing the upstream package.
 */
export type RateLimitBudgetResolver = any;
/**
 * EvmNetwork is the EVM-specific view of a Network. Callers read the head
 * through EvmHeadOf, which type-asserts and degrades to the zero Head.
 */
export type EvmNetwork = Network;
/**
 * EvmHead is one lane's head (spec §6.4, §6.5), published as one value. The
 * zero Head is an unknown one. Latest, LatestHash and Firm are the lane's
 * one view, the chain tracker's; the rest is the head loop's number facts.
 */
export interface EvmHead {
    /**
     * Latest is the view's Head: the highest pin one counted hash vote
     * holds, undisputed, within every guarantee, sticky until the pins move.
     */
    latest: number;
    /**
     * LatestHash is Latest's hash, the hash every transport sends there.
     */
    latesthash: string;
    /**
     * Firm is the highest block at or below Latest that q voters hold;
     * routing and the refusal rule read it, nothing serves it alone.
     */
    firm: number;
    /**
     * Finalized is the q-th highest voter finalized number, at most Latest.
     */
    finalized: number;
    /**
     * Leader is the highest voter within Latest + maxRetryableBlockDistance.
     */
    leader: Upstream;
    /**
     * Ceiling is the raw max report of the lane's counted upstreams, at
     * least Latest, which exists; 0 while any of them has none.
     */
    ceiling: number;
    /**
     * OldestReportAt is when the oldest counted report's evidence was
     * taken: a poll's send time, a push's receive time; zero while one has
     * none.
     */
    oldestreportat: any;
    /**
     * Reach and ReachAt are the counted report that puts the chain
     * furthest once the blocks it made since each report are counted:
     * Reach its head, ReachAt when its evidence was taken; zero ReachAt
     * while a report has none. The refusal rule's near future reads them
     * (ReachNow): no counted upstream can hold a block far above it.
     */
    reach: number;
    reachat: any;
    /**
     * CeilingPeak is the highest Ceiling this instance published for the
     * lane, and CeilingFellAt when Ceiling last fell below the one before
     * it: a cursor between the two heights names a block no upstream
     * reports any more (spec §10.1, §19 C16).
     */
    ceilingpeak: number;
    ceilingfellat: any;
    /**
     * Anchored is set when the read follows the cache's fresh head
     * (evm.servedTip.followCacheHead): Latest is at most that head, and a
     * read of latest is served from the cache or by number, never sent to
     * an upstream as the tag. Unset with no cache head, or a stale one.
     */
    anchored: boolean;
}
/**
 * HeadRule is the refusal rule's row for block N on a request (spec §6.4).
 */
export type HeadRule = number;
/**
 * HeadServe: N ≤ Firm, or Latest or Firm unknown (tags and numbers
 * reach upstreams unchanged).
 */
export declare const HeadServe: HeadRule;
/**
 * HeadThin: Firm < N ≤ Latest: fewer than q voters hold N yet.
 */
export declare const HeadThin: HeadRule;
/**
 * HeadBand: Latest < N ≤ ceiling, or the ceiling is unknown.
 */
export declare const HeadBand: HeadRule;
/**
 * HeadFuture: above the ceiling, every counted report younger than
 * 1 bt: no counted upstream has N yet.
 */
export declare const HeadFuture: HeadRule;
/**
 * HeadStale: above the ceiling, a counted report 1 bt old or older:
 * those reports are Asked before N is decided again. Never a request's
 * verdict.
 */
export declare const HeadStale: HeadRule;
/**
 * HeadRefusal is the refusal rule's verdict for one request's block, taken
 * once (spec §6.4), and the retryable misses its legs got since.
 */
export interface HeadRefusal {
    rule: HeadRule;
    block: number;
    /**
     * Latest is the Latest Block was decided against, 0 while the head
     * was unknown: then no block was promised.
     */
    latest: number;
    /**
     * Ceiling is the ceiling Block was decided against: the one the
     * near-future wait saw when Waited.
     */
    ceiling: number;
    /**
     * Waited: N, near the ceiling, waited up to W for it (spec §6.4 near
     * future).
     */
    waited: boolean;
    /**
     * Held: Block is pinned in the lane's view, so it exists; only who
     * holds it is open. Nothing Asks an upstream for it: each attempt
     * waits for the upstream that most likely holds it soonest (spec §6.4
     * held).
     */
    held: boolean;
}
/**
 * RefusalLeg is one execution of a request: a consensus slot, a hedge
 * leg, or a retry round's. One goroutine runs it.
 */
export interface RefusalLeg {
}
/**
 * MissVerdict is what an empty or missing answer above Firm is to the leg
 * that got it.
 */
export type MissVerdict = number;
/**
 * MissRetry: the leg's one retryable miss; the leg retries.
 */
export declare const MissRetry: MissVerdict;
/**
 * MissFinal: the answer after the leg's miss, sent as the upstream
 * gave it.
 */
export declare const MissFinal: MissVerdict;
/**
 * SvmNetwork is the SVM-specific view of a Network. Production Network
 * implementations satisfy this automatically when the underlying network is
 * SVM; EVM networks correctly fail the assertion.
 */
export type SvmNetwork = Network;
export type QuantileTracker = any;
export type TrackedMetrics = any;
/**
 * ResultPresence classifies the semantic presence of a JSON-RPC result value
 * (HTTP 200 / non-error response) given the RPC method that produced it.
 * Replacing the old syntax-only IsBytesEmptyish heuristic (which treated
 * valid scalar zeros like "0x0" and "0x" identically to null), ResultPresence
 * distinguishes three fundamentally different outcomes:
 *   - ResultPresent: a complete, authoritative answer — including valid scalar
 *     zeros ("0x0", "0x00...0", "0x", 0, false, ""), non-empty objects/arrays,
 *     and any unlisted/unknown method (safe by default).
 *   - ResultEmptySet: an empty JSON array ("[]") returned by a collection
 *     method (range queries or block-scoped receipt/trace collections).
 *   - ResultAbsent: JSON null, empty result bytes, or an empty JSON object
 *     ("{}") on a point-object lookup — meaning the upstream has no data for
 *     the requested entity.
 */
export type ResultPresence = number;
export declare const ResultPresent: ResultPresence;
export declare const ResultEmptySet: ResultPresence;
export declare const ResultAbsent: ResultPresence;
/**
 * ShadowPresenceError is the presence label emitted on shadow comparison
 * telemetry when either the primary or shadow request returned an error
 * instead of a JSON-RPC result.
 */
export declare const ShadowPresenceError = "error";
/**
 * ServedTipPick is the picker's output.
 */
export interface ServedTipPick {
    /**
     * Tip is the value to advertise as latest/finalized: the highest block
     * number that at least quorum of the inputs have already reached (all of
     * them when there are fewer inputs than the quorum), or 0 when there are
     * no valid inputs.
     */
    tip: number;
    /**
     * Freshest is the freshest CORROBORATED view: the 2nd-highest valid input
     * (or the only input when N=1) — the reference for the deliberate-lag
     * gauge (Freshest - Tip). Using the 2nd-highest instead of the raw max
     * means a single rogue far-future upstream cannot inflate the lag gauge.
     * The absolute per-upstream maxima remain observable via
     * erpc_upstream_latest_block_number.
     */
    freshest: number;
    /**
     * Max is the highest valid input: the raw ceiling no pick may exceed. It is
     * deliberately not corroborated — a ceiling a single rogue can only RAISE
     * cannot be used to make a caller serve anything the rogue chose — and it
     * is the one place a lone far-ahead head is still visible to callers.
     */
    max: number;
    /**
     * Inputs is the number of valid (> 0) heads.
     */
    inputs: number;
}
/**
 * ServedTipQuorum is how many voters must already have a block before it is
 * served: a fixed count (>= 1), or ServedTipQuorumMajority for floor(N/2)+1 of
 * the N voters. The zero value is DefaultServedTipQuorum. In YAML/JSON it is a
 * positive integer or the string "majority".
 */
export type ServedTipQuorum = number;
/**
 * ServedTipQuorumMajority requires a strict majority of the voters.
 */
export declare const ServedTipQuorumMajority: ServedTipQuorum;
/**
 * Invariant is one chain-tracking invariant (spec §15.3) counted by
 * erpc_chain_tracker_invariant_violations_total (§17).
 */
export type Invariant = string;
export declare const InvariantSentAboveHead: Invariant;
export declare const InvariantTapGap: Invariant;
export declare const InvariantRemovedUnsent: Invariant;
export declare const InvariantPinsUnlinked: Invariant;
export declare const InvariantFinalHashChanged: Invariant;
export declare const InvariantLatestRegressed: Invariant;
/**
 * TimeoutFunc computes the timeout for a request. Returns nil when no
 * timeout applies (caller skips context.WithTimeout).
 */
export type TimeoutFunc = any;
export type Scope = string;
/**
 * Policies must be created with a "network" in mind,
 * assuming there will be many upstreams e.g. Retry might endup using a different upstream
 */
export declare const ScopeNetwork: Scope;
/**
 * Policies must be created with one only "upstream" in mind
 * e.g. Retry with be towards the same upstream
 */
export declare const ScopeUpstream: Scope;
export type UpstreamType = string;
/**
 * CordonClass is the typed reason-category a cordon carries. The consensus
 * selector matches on this class, never on the free-text cordon reason (which
 * is diagnostic only), so the eval never couples to the message text of a
 * cordon-producing call site. An upstream can hold several classes at once —
 * the health tracker stores one flag per class (see health.Tracker), so
 * classes do not overwrite each other and Uncordon clears only its own class.
 * The class is a required parameter at every call site, so there is no runtime
 * "unknown" class: a class added in the future must be mapped explicitly by the
 * selector before it can ever permit a downgrade — fail closed by construction.
 */
export type CordonClass = string;
/**
 * CordonClassPunishment is set by the consensus executor's misbehavior
 * sitout. It BLOCKS role-gated fallback: a punished upstream anywhere pins
 * the request to the strictest policy.
 */
export declare const CordonClassPunishment: CordonClass;
/**
 * CordonClassAvailability is set by the EVM state poller (chain-identity
 * mismatch) and the SVM state poller (lag / unhealthy). It ALLOWS role-gated
 * fallback — a genuine availability failure is the case fallback exists for.
 */
export declare const CordonClassAvailability: CordonClass;
/**
 * CordonClassOperator is set by the admin API. It BLOCKS fallback (fail
 * closed): an admin cordon is undifferentiated between maintenance and
 * distrust, so it is read as distrust.
 */
export declare const CordonClassOperator: CordonClass;
/**
 * HealthTracker is an interface for tracking upstream health metrics.
 * `finality` is the DataFinalityState the request resolved to —
 * `DataFinalityStateAll` when the caller can't determine finality
 * (legacy call sites, internal probes, batch retries). Cordon/Uncordon
 * stay finality-agnostic because cordoning is an admin-level decision
 * about an entire (upstream, method) pair, not a per-finality bucket.
 * Cordon and Uncordon stay class-less so existing tracker implementations
 * keep compiling. Class-aware cordoning is the optional ClassedHealthTracker.
 */
export type HealthTracker = any;
/**
 * ClassedHealthTracker is the optional capability for a cordon that carries a
 * class. The consensus selector reads CordonClasses. A tracker that does not
 * implement this still receives HealthTracker.Cordon/Uncordon; the class is
 * not stored, and the selector does not treat that upstream as
 * availability-only (the only class that permits a policy downgrade).
 */
export type ClassedHealthTracker = any;
export type Upstream = any;
/**
 * ClassedUpstream is the optional capability for an upstream that records a
 * cordon class. In-tree upstreams implement it. Out-of-tree upstreams keep
 * the class-less Upstream.Cordon/Uncordon methods.
 */
export type ClassedUpstream = any;
/**
 * MaxGrpcConnPoolSize is the upper bound accepted for a gRPC connection-pool
 * size. It guards against a fat-fingered value opening an absurd number of
 * connections to each backing server; it is not a recommended operating point.
 */
export declare const MaxGrpcConnPoolSize = 256;
//# sourceMappingURL=generated.d.ts.map