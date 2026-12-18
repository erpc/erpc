# Generic Peer Mesh: Decoupled Cross-Instance Sharing for eRPC

Status: approved design; implementation in progress on `feat/peer-mesh`. Plan: [plan.md](plan.md).

## 1. Motivation & Goals

When `N` eRPC instances run behind a load balancer in the same region (typically 2 to 20 instances, or larger pools with gossip) or across multiple regions, each instance independently repeats identical background and hot-path work:

1. **Duplicate state polling**: Every instance polls EVM `latest`, EVM `finalized`, and SVM `getSlot` (`processed` / `finalized`) on the same upstream endpoints unless a centralized Redis instance is configured for Head Mesh.
2. **Duplicate chain tracker fetches**: Every instance with active taps or integrity checks fetches the exact same recent block headers and `eth_getBlockReceipts` from upstreams.
3. **Unserved held data**: Even on a single instance, `ChainTracker` already holds verified tip block receipts and headers in memory (within `reorgWindow`) for logs taps and integrity checks, yet client `eth_getBlockReceipts`, `eth_getTransactionReceipt`, and tip-window `eth_getLogs` calls still miss local memory and traverse cache/upstreams.
4. **Cold-instance warmup**: Newly scaled instances start with blank upstream health memory—re-discovering cordoned upstreams, head-benched lagging nodes, and deterministic `eth_getLogs` block-range caps on live client requests.
5. **Redis operational coupling**: Running Redis solely to share transient coordination state adds an extra failure domain, network hop, and operational burden in environments where instances can already reach each other directly over the local network or a service mesh.

### Design Principles

1. **Opt-in everywhere**: Disabled by default (`mesh.enabled: false`). Existing deployments without `mesh:` behave identically.
2. **Strict three-way decoupling**:
   - **Peer discovery** (`mesh/discovery`: `static`, `dns`, `kubernetes`, or future drivers) only resolves live `Peer` endpoints and topology metadata.
   - **Transport** (`mesh/transport`: `direct` HTTP/2 peer-to-peer primary, `redis` secondary fallback) only moves opaque bytes across peers or Redis.
   - **Generic core pipelines** (`mesh`: `Topic[T]`, `Store[K, V]`, `Lease[K]`, and `SharedStateRegistry` bridge) are domain-agnostic so current and future features (state pollers, chain tracker receipts/headers, upstream health hints, shared response caches, auth/API-key decision caches, rate-limit hints) share one framework.
3. **Zero-Redis capable**: Direct peer-to-peer transport can completely replace Redis for state pollers (`EvmStatePoller`, `SvmStatePoller`, Head Mesh) and all mesh pipelines, while keeping Redis as a first-class secondary transport for environments where instances cannot connect directly.
4. **Zero service-mesh lock-in**: Direct transport speaks standard HTTP/2 (`h2c` or TLS/mTLS). Service meshes such as Linkerd, Istio, or Envoy proxy and encrypt traffic transparently without any mesh-specific code inside eRPC.
5. **Best-effort, never degrading**: Adding instances improves freshness, hit rate, and upstream efficiency without degrading worst-case client tail latency or correctness:
   - Async `Topic` pushes run off the request path (**0 ms** client overhead).
   - Pull-on-miss `Store.Get` calls enforce a hard deadline (default **5 ms** regional) and per-peer circuit breakers (`3` consecutive failures open for `10 s`).
   - Every cryptographic/blockchain payload pulled from a peer is verified locally against the receiving instance's own header/bloom/hash before acceptance.
   - Soft `Lease` ownership uses **trust-before-skip**: followers fall back to local polling immediately if the owner stops publishing within pace.
6. **Multi-scale & topology-aware**:
   - Optimized for small-to-medium regional pools (`N < 20` instances) using direct fan-out and Zero-RTT Rendezvous Hashing (HRW).
   - Automatically bounds fan-out for larger pools (`N > 20`) via bounded fanout-`k` gossip with message-ID deduplication.
   - Supports `region` (default) and `global` (cross-region opt-in) pipeline scopes with locality preference (`same-zone -> same-region -> cross-region`).

---

## 2. Layered Architecture

```
+-----------------------------------------------------------------------+
|                       Domain Pipelines                                |
|  [Chain Tracker]   [State Pollers]   [Health Hints]   [Future: Auth,  |
|  held-answer +     EVM latest/fin,   cordons, bench,  L1.5 cache,     |
|  zstd receipts     SVM slots, demand getLogs caps     rate limits]    |
+-----------------------------------------------------------------------+
                                   |
                                   v
+-----------------------------------------------------------------------+
|                    Core Generic Mesh (package mesh)                   |
|   Topic[T] (async push)  |  Store[K,V] (pull KV)  |  Lease[K] (HRW)   |
|   Topology Scoping (region | global)  |  SharedStateRegistry Bridge   |
+-----------------------------------------------------------------------+
                 |                                      |
                 v                                      v
+-----------------------------------+   +-------------------------------+
|  Transport (mesh/transport)       |   |  Discovery (mesh/discovery)   |
|  - direct (HTTP/2 h2c / TLS)      |   |  - static (explicit list)     |
|  - redis  (RedisConnector adapter)|   |  - dns (A/AAAA/SRV records)   |
|                                   |   |  - kubernetes (EndpointSlice) |
+-----------------------------------+   +-------------------------------+
```

### 2.1 Layer 1: Peer Discovery (`mesh/discovery`)

```go
type Peer struct {
    ID     string            // Stable peer identifier (instanceId, pod name, or resolved addr)
    Addr   string            // Reachable host:port for direct transport
    Region string            // Topology region (e.g. "us-east-1"); "" = default region
    Zone   string            // Optional availability zone (e.g. "us-east-1a")
    Meta   map[string]string // Extensible labels/capabilities
    Ready  bool              // True when peer is ready to serve mesh traffic
}

type Discoverer interface {
    Start(ctx context.Context) error
    Peers() []Peer
    Subscribe() (<-chan []Peer, func())
    Close() error
}
```

Built-in drivers (zero heavy external SDKs):

| Driver | Config | How it works | Typical environments |
|---|---|---|---|
| `static` | `peers: ["10.0.0.1:4090", ...]` or structured `{id, addr, region, zone}` | Emits static peer list immediately; optional periodic peer handshake updates IDs/regions. | VMs, bare metal, Docker Compose, local multi-instance setups, cross-region gateways |
| `dns` | `hostname`, `port`, `recordType: a\|srv`, `refreshInterval` (default `5s`) | Resolves A/AAAA or SRV records via Go's standard `net.Resolver`. Filters self address; exchanges `/mesh/v1/info` handshake to learn peer IDs/regions/zones. | Kubernetes headless Service, AWS Cloud Map, Consul DNS, Fly.io, Nomad, Docker DNS |
| `kubernetes` | `namespace`, `service` or `labelSelector`, `portName` / `port`, `refreshInterval` | Lightweight HTTP list/watch against the in-cluster Kubernetes `discovery.k8s.io/v1` EndpointSlice API using standard `net/http` (TLS 1.3 minimum by default; custom TLS via `KubernetesOptions.HTTPClient`) + mounted service account token and CA cert. Zero `k8s.io/client-go` dependency. | Kubernetes clusters wanting immediate EndpointSlice readiness and node zone metadata |

### 2.2 Layer 2: Transport (`mesh/transport`)

```go
type Scope string

const (
    ScopeRegion Scope = "region" // Same region only (default for hot/latency-sensitive pipelines)
    ScopeGlobal Scope = "global" // All peers across regions, sorted zone -> region -> remote
)

type Message struct {
    ID      string // Dedup ID for multi-hop gossip
    Topic   string
    Key     string
    Sender  string
    Region  string
    SentAt  int64  // Unix nanoseconds
    TTL     uint8  // Remaining gossip hops (0 = direct fan-out)
    Payload []byte
}

type Transport interface {
    Start(ctx context.Context) error
    Close() error
    Self() discovery.Peer
    Peers(scope Scope) []discovery.Peer

    RegisterTopic(topic string, handler func(ctx context.Context, msg Message))
    Publish(ctx context.Context, scope Scope, topic, key string, payload []byte) error

    RegisterStore(namespace string, getter StoreGetter, putter StorePutter)
    Get(ctx context.Context, scope Scope, namespace, key string) (val []byte, found bool, err error)
    Put(ctx context.Context, scope Scope, namespace, key string, val []byte, ttl time.Duration) error

    Owner(scope Scope, key string) (discovery.Peer, bool)
    TryAcquireLease(ctx context.Context, scope Scope, key string, ttl time.Duration) (bool, error)
}
```

#### Primary Driver: `direct` (HTTP/2 Peer-to-Peer)

- **Protocol**: Standard HTTP/2 (`h2c` over plaintext TCP, or TLS 1.3+ / mTLS when `tls:` is configured — TLS 1.2 is rejected by default). Standard HTTP/2 works natively through Linkerd, Istio, Envoy, or direct VPC networking with zero service-mesh-specific code.
- **Dedicated peer server**: Binds on `mesh.listen` (default `:4090`) and advertises `mesh.advertise` (auto-detected from `POD_IP` / non-loopback IP + listen port when omitted).
- **Optional authentication**: Shared bearer token (`mesh.auth.token`, constant-time comparison on `Authorization: Bearer <token>`) and/or mutual TLS.
- **Endpoints**:
  - `GET /mesh/v1/info`: Returns JSON `Peer` metadata (`id`, `region`, `zone`, `addr`, `version`). Allows `dns` and `static` peers to learn each other's stable `ID`, `Region`, and `Zone` without external config.
  - `POST /mesh/v1/push`: Accepts framed JSON/binary push envelopes (single or batched messages, bounded by `maxPushBytes`, default `4 KiB` per message).
  - `GET /mesh/v1/kv/{namespace}/{key}`: Direct pull-on-miss lookup served from the owning peer's registered `StoreGetter` (e.g., directly from `ChainTracker.receipts` without copying into a separate cache). Supports `Accept-Encoding: zstd` / `Content-Encoding: zstd` using eRPC's existing `github.com/klauspost/compress/zstd`.
  - `PUT /mesh/v1/kv/{namespace}/{key}`: Optional best-effort replication into the owning peer's `StorePutter`.
- **Ownership & Zero-RTT Leases (HRW)**:
  - `Owner(scope, key)` computes Highest Random Weight (Rendezvous) Hashing using FNV-1a/xxhash64 over `(peer.ID, key)` across all ready, circuit-closed peers in `scope` (including `Self`).
  - `TryAcquireLease(ctx, scope, key, ttl)` checks `Owner(scope, key) == Self` in **0 RTT (nanoseconds)**!
  - Because `HRW` is deterministic and minimal-disruption, when one instance joins or leaves an `N`-instance pool, only `1/N` of keys change owner.
  - During transient peer-view skew (e.g., 1–5 s during rolling restarts), at most 2 instances temporarily think they own a key (doing redundant polls) or 0 instances publish for a brief moment (followers automatically fall back to local polling via the existing trust-before-skip rule). Correctness and freshness are never compromised.
- **Scaling (`N <= 20` vs `N > 20`)**:
  - When `len(peers(scope)) <= directFanoutLimit` (default `20`): `Publish` sends asynchronously over pooled persistent HTTP/2 connections directly to each peer in `scope` (non-blocking bounded per-peer send queue; slow peers drop oldest/newest and open their circuit breaker rather than stalling the publisher).
  - Because each instance owns `1/N` of keys under HRW, total fleet publish rate `H` yields per-instance egress `(H/N) * (N-1) < H` (`O(1)`) and ingress `(N-1) * (H/N) < H` (`O(1)`).
  - When `len(peers(scope)) > directFanoutLimit`: `Publish` selects `k = gossipFanout` (default `6`) random peers with `TTL = 3`, and receivers forward unseen `Message.ID`s (tracked in a bounded LRU dedup ring) with `TTL - 1`.
- **Failure Isolation**:
  - Every peer has an independent circuit breaker (`failureThreshold: 3`, `openTimeout: 10s`, half-open probe on next call).
  - Every `Get` enforces `regionalTimeout` (default `5ms`) for same-region peers and `crossRegionTimeout` (default `25ms`) for remote-region peers. If the primary HRW owner misses or times out within budget, at most one fallback peer (if hinted or next HRW rank) may be tried if budget remains; otherwise `Get` returns `(nil, false, nil)` cleanly so the caller proceeds to cache/upstream immediately.

#### Secondary Driver: `redis` (Redis Fallback Transport)

- Wraps eRPC's existing `data.RedisConnector` (`github.com/redis/go-redis/v9`) using the exact same `Transport` interface:
  - `Publish` / `RegisterTopic` -> Redis `PUBLISH` / `SUBSCRIBE` (keyed by `prefix:mesh:v1:{scope}:{topic}`)
  - `Get` / `Put` -> Redis `GET` / `SETEX` (keyed by `prefix:mesh:v1:kv:{namespace}:{key}`, with zstd compression)
  - `TryAcquireLease` -> Atomic Lua `SET NX PX` / owner renewal (reusing existing `TryAcquireHeadLease` semantics)
- Core pipelines (`Topic`, `Store`, `Lease`, state pollers, chain tracker, health hints) contain **zero Redis-specific code**—switching between `direct` and `redis` is a single config line (`mesh.transport.driver`).

### 2.3 Layer 3: Core Generic Pipelines (`package mesh`)

`mesh.Mesh` wraps a `Transport` and exposes typed, reusable generic primitives plus Prometheus metrics:

- `mesh.NewTopic[T](m, name, opts)` -> `Publish(ctx, key, value)`, `Subscribe(handler func(sender string, key string, value T))`
- `mesh.NewStore[V](m, namespace, opts)` -> `RegisterLocal(getter, putter)`, `Get(ctx, key) (V, bool)`, `Put(ctx, key, val, ttl)`
- `mesh.NewLease(m, namespace, opts)` -> `Owner(key)`, `IsOwner(key)`, `TryAcquire(ctx, key, ttl)`
- `mesh.NewSharedStateRegistry(m, opts)` -> implements `data.SharedStateRegistry` AND `data.HeadMeshRegistry` directly on top of `mesh.Topic`, `mesh.Store`, and `mesh.Lease`. When `mesh.enabled: true` and `database.sharedState` is not explicitly configured with another connector (or configured with `driver: mesh`), `ERPC` automatically wires `mesh.SharedStateRegistry` so all state pollers and counters work out of the box with zero Redis!

---

## 3. Configuration Schema (`common/config.go`)

```yaml
mesh:
  enabled: true
  instanceId: "${POD_NAME}"          # Optional; defaults to INSTANCE_ID / POD_NAME / HOSTNAME
  region: "${REGION}"                # Optional topology tag; "" = single default region
  zone: "${ZONE}"                    # Optional availability zone for locality preference
  listen: "0.0.0.0:4090"             # Direct transport bind address (HTTP/2 h2c or TLS)
  advertise: "${POD_IP}:4090"        # Address advertised to peers (auto-detected if empty)
  followerOnly: false                # If true, never claims poller leases; consumes peer state only
  auth:
    token: "${MESH_TOKEN}"           # Optional shared bearer token (not needed when using mTLS/Linkerd)
  tls:                               # Optional TLS / mTLS (TLS 1.3 minimum) for direct transport without a service mesh
    enabled: false
    cert: ""
    key: ""
    ca: ""
  discovery:
    driver: "dns"                    # "static" | "dns" | "kubernetes"
    refreshInterval: "5s"
    dns:
      hostname: "erpc-headless.default.svc.cluster.local"
      port: 4090
      recordType: "a"                # "a" (A/AAAA) | "srv"
    static:
      peers:
        - addr: "10.0.0.11:4090"
          region: "us-east-1"
    kubernetes:
      namespace: "default"
      service: "erpc-headless"
      portName: "mesh"
      port: 4090
  transport:
    driver: "direct"                 # "direct" (default) | "redis"
    direct:
      requestTimeout: "5ms"          # Hard regional Store.Get budget
      crossRegionTimeout: "25ms"     # Hard cross-region Store.Get budget (global scope only)
      pushTimeout: "200ms"           # Async push timeout
      maxPushBytes: 65536            # Max uncompressed bytes per Topic message (zstd >= 512B)
      maxStoreBytes: 16777216        # Max payload bytes per Store value (16 MiB)
      directFanoutLimit: 20          # <= 20 direct fan-out; > 20 gossip fanout-k
      gossipFanout: 6
      circuitBreakerThreshold: 3
      circuitBreakerCooldown: "10s"
    redis:                           # Only used when transport.driver == "redis"
      keyPrefix: "erpc:mesh"
      connector:
        driver: "redis"
        redis:
          addr: "redis:6379"
  pipelines:
    chainTracker:
      enabled: true                  # Default true when mesh is enabled
      observeOnly: false             # Shadow mode: sample shadow_* metrics without serving from tracker
      serveHeldAnswers: true         # Answer tip receipts/logs from local/peer tracker memory
      scope: "region"                # "region" | "global" (global allows cross-region immutable blockHash pulls)
      receiptsTtl: "2m"
    statePollers:
      enabled: true                  # Default true when mesh is enabled
      observeOnly: false             # Shadow mode: sample shadow_follower_skip metrics without skipping local polls
      evmLatest: true
      evmFinalized: true
      svmSlots: true
      demandHeartbeats: true
      leaseTtl: "15s"
      fallbackAfter: "2s"
    healthHints:
      enabled: true                  # Default true when mesh is enabled
      observeOnly: false             # Shadow mode: evaluate peer hints and emit shadow_would_apply without cordoning
      publishInterval: "1s"
      cordonTtl: "30s"
      rangeLimitTtl: "5m"
      minPeerQuorum: 2               # Peers required to apply cordon hint when local pod has recent traffic
```

Backward compatibility:
- Existing `database.sharedState.headMesh` configs continue to work unchanged.
- When `mesh.enabled: true`, `mesh` provides the unified implementation for Head Mesh + all new pipelines; `database.sharedState` is no longer required for `direct` transport.

---

## 4. Domain Pipelines Specification

### 4.1 Pipeline 1: Chain Tracker Held-Answer Reads & Shared Receipt Store

#### A. Local Held-Answer Reads (Single-Pod & Mesh)
Runs in `Network.Forward` right before `cacheDal.Get` (after `HandleProjectPreForward`, `requestHead`, and multiplexer deduplication):
- **Guards** (must all pass, else fall through immediately to cache/upstream):
  1. Network architecture is EVM and `ChainTracker` is initialized for the request's selector lane (`n.laneTracker(sel)`).
  2. `!req.ShouldSkipCacheRead("")`.
  3. Request is NOT running a consensus policy (`!failsafeExecutor.runsConsensus(req)`).
  4. Request is not an internal tracker fetch (`req.UpstreamPolicies() == common.UpstreamPoliciesConfigured`).
  5. Network has no matching `staticResponse`.
- **Supported methods**:
  1. `eth_getBlockReceipts(blockNumber | blockHash | "latest" | "finalized")`:
     - Resolves concrete block hash from `ChainTracker.View()` (for block number/tag) or directly (for 32-byte `blockHash`).
     - Looks up `heldReceipts` in `ChainTracker.receipts` (must have `!r.fromLogs`, i.e., genuine full receipts, never synthetic logs-only entries).
     - On local miss for a pinned/held header in window (when peer mesh `chainTracker` pipeline is enabled): performs best-effort `mesh.Store.Get` (`<= 5ms`) keyed by `chainId/blockHash`, runs full local `parseReceipts` + `logsBloom` verification against the local held header, stores into `ChainTracker.receipts` on pass, and returns verbatim JSON array!
     - Returns response with `SourceLocal` (and metric outcome `local` or `peer`).
  2. `eth_getTransactionReceipt(txHash)`:
     - `ChainTracker` maintains a bounded `txIndex sync.Map` (`txHash -> blockHash`) lazily or eagerly populated when full `heldReceipts` (`!fromLogs`) are held and cleaned up on `evictReceipts`.
     - If `txHash` maps to a currently held `heldReceipts`, extracts and returns that exact receipt's verbatim JSON.
     - **Important**: A miss NEVER returns `null`; it always falls through to cache/upstream (a tx may belong to an older block outside `reorgWindow` or a not-yet-held block).
  3. `eth_getLogs(filter)`:
     - Parses filter with existing `architecture/evm/logfilter.Parse`.
     - **Case 1 (`blockHash`)**: Resolves held header `h` for `blockHash`.
       - If `bloomGate.provesNoLogs(h, filter.MayMatch)` -> immediately answers `[]`!
       - Else if `heldReceipts` is present locally (or pulled from peer `mesh.Store` within `5ms` and verified locally!) -> runs `heldReceipts.match(filter)` and returns verbatim JSON log array!
     - **Case 2 (`fromBlock`..`toBlock`, concrete numbers within `reorgWindow` pins)**:
       - Checks that EVERY height `b` in `[fromBlock..toBlock]` is pinned in `ChainTracker.View()`.
       - For each pinned block `b`: either `bloomGate.provesNoLogs(h, filter.MayMatch)` (0 logs proven), OR `heldReceipts` is present locally, OR (for small missing count `<= 4` blocks) pulled from peer `mesh.Store` within remaining `5ms` total budget and verified locally.
       - Only if **100% of blocks in `[fromBlock..toBlock]`** are resolved does it assemble the exact concatenated JSON array in canonical block/log order and return it! If any block cannot be resolved, falls through completely to cache/upstream (never returns partial logs).

#### B. Peer Sharing for `ChainTracker` Background Fetches
- In `ChainTracker.runJob` (before launching a vendor `eth_getBlockReceipts` sweep) and in header walk fetches:
  - First tries `mesh.Store.Get("chain/receipts", key)` with `5ms` budget.
  - Because `receiptsJob` only starts on a pinned block whose `chainHeader` is already held locally, any peer-returned zstd-compressed receipts payload is verified with the exact same `parseReceipts` + `bloomMatch` check as a vendor answer.
  - On verified peer hit: calls `holdReceipts(r, "")`, skipping the vendor RPC completely!
  - Whenever a pod holds full verified receipts (`!r.fromLogs`), its `StoreGetter` immediately serves zstd-compressed `r.raw` to any peer that asks. In addition, the pod emits a tiny (`< 128B`) `Topic` availability hint `{chainId, blockHash, peerId}` so peers know directly which pod already fetched a block even if a non-owner fetched it first.

### 4.2 Pipeline 2: Unified State Pollers over Generic Mesh

1. **EVM `latest` head sharing**:
   - `EvmStatePoller` uses `mesh.Topic` (`poller/evm/latest`) + `mesh.Lease` (`poller/evm/latest/<upstreamKey>`) via the `SharedStateRegistry` / `HeadMeshRegistry` bridge (or directly from `mesh.Mesh`), preserving the proven 3-head trust-before-skip circuit breaker (`headMeshTrustRun = 3`) and `FallbackAfter` automatic local fallback.
   - Works identically over `direct` (zero Redis!) or `redis` transport.
2. **EVM `finalized` head sharing**:
   - Extends the same single-owner `Lease` + `Topic` (`poller/evm/finalized`) pattern to `RefreshFinalized` / `fetchFinalized`.
   - Owner publishes `{number, hash, rawHeader, sentAt, leader}`; followers skip redundant `eth_getBlockByNumber("finalized")` vendor calls while owner publishes within `finalizedPollerDebounce + fallbackAfter`, falling back locally if owner goes silent.
3. **SVM slot & ledger floor sharing**:
   - `SvmStatePoller` shares `{processedSlot, finalizedSlot, firstAvailableSlot, sentAt, leader}` over `mesh.Topic` (`poller/svm/slot`) with `mesh.Lease` (`poller/svm/slot/<upstreamKey>`).
   - Followers apply received slots through `SuggestLatestSlot` / `SuggestFinalizedSlot` (activating the existing traffic/external-slot gate!) and only poll directly if the owner stops publishing for `2 * debounce + fallbackAfter`.
4. **Poll-on-demand heartbeats**:
   - Networks with active client traffic or open taps broadcast a compact heartbeat `{networkId, activeUntil}` on `mesh.Topic` (`poller/demand`) at most once every `30s`.
   - Keeps idle networks silent across the whole cluster while preventing cold-start wake storms when a new instance boots on a busy network.

### 4.3 Pipeline 3: Async Upstream Health & Cordon Hints

- Periodically (every `publishInterval`, default `1s`) and edge-triggered on cordon/uncordon transitions, each instance publishes a compact snapshot (`< 2 KiB`) per active network on `mesh.Topic` (`health/hints`):
  - `cordons`: list of `{upstreamId, method, class, reason, setAtMs}` for availability and punishment cordons (never admin-override loops; admin recovery epochs are already synced).
  - `headBenched`: list of `{upstreamId, benchedAtMs}`.
  - `getLogsMaxRange`: list of `{upstreamId, maxBlocks}` learned deterministic range caps.
- **Anti-poisoning consumption rules**:
  - Hints expire automatically after `cordonTtl` (`30s`) / `rangeLimitTtl` (`5m`).
  - **Local proof always wins**: If this instance recorded a successful response from `upstreamId` more recently than the peer hint's `setAtMs`, the cordon/bench hint is ignored.
  - **Cold-instance warmup vs steady state**:
    - If this instance has **zero recent requests** to `upstreamId` (freshly scaled pod or cold upstream), a single peer's fresh cordon/bench hint marks the upstream advisory-deprioritized / cordoned until TTL expires or a probe succeeds.
    - If this instance already has local traffic on `upstreamId`, a cordon hint requires `minPeerQuorum` (default `2`) distinct peers to agree within `cordonTtl` before applying—making it impossible for one network-partitioned peer to poison a healthy upstream for the rest of the fleet.
  - Deterministic `getLogsMaxRange` caps are applied immediately via `Network.NoteGetLogsRangeLimit` (taking the tightest positive cap, never enabling splitting where static threshold is `<= 0`).

---

## 5. Observability (Prometheus Metrics)

All metrics are generic, low-cardinality, and follow eRPC's existing `erpc_mesh_*` naming conventions:

- `erpc_mesh_peers_active{scope}` (Gauge): Current ready peers visible in scope (`region` / `global`).
- `erpc_mesh_topic_messages_total{topic,direction,outcome}` (Counter): `direction="sent|received"`, `outcome="ok|dropped|oversized|dedup|error"`.
- `erpc_mesh_store_requests_total{namespace,direction,outcome}` (Counter): `direction="client|server"`, `outcome="hit|miss|timeout|breaker_open|verify_failed|error"`.
- `erpc_mesh_store_duration_seconds{namespace,outcome}` (Histogram): Peer KV lookup latency.
- `erpc_mesh_peer_breaker_open{peer}` (Gauge, bounded / optional or aggregated `erpc_mesh_breakers_open` Gauge to keep cardinality low!): Number of peers with open circuit breakers.
- `erpc_tracker_held_answer_total{project,network,method,source}` (Counter): Client reads answered directly from `ChainTracker` memory (`source="local|peer|bloom_empty"`).
- `erpc_mesh_health_hints_total{kind,outcome}` (Counter): `kind="cordon|head_bench|getlogs_range"`, `outcome="published|applied|ignored_local_fresh|ignored_quorum"`.

---

## 6. Security & Failure Modes

| Failure Mode | Mitigation |
|---|---|
| Peer hangs or becomes slow | Hard `5ms` `Store.Get` context deadline + per-peer circuit breaker (`3` failures -> `10s` open) + non-blocking bounded push queues. Worst-case client overhead is strictly capped at `5ms` on local miss and `0ms` on push pipelines. |
| Peer crashes or scales down | `dns`/`kubernetes` discovery removes dead peer; HRW shifts only `1/N` of keys; circuit breaker immediately stops hitting dead peer before discovery even ticks; poller followers fall back locally within `pace + fallbackAfter`. |
| Split-brain / stale peer list during rollout | HRW may briefly assign 2 owners (harmless duplicate poll) or 0 owners (followers fall back locally). Never causes stale data or outages. |
| Malicious or buggy peer sends bad receipts | Every peer receipt payload is verified locally against the receiving pod's own held `chainHeader` (`blockHash`, `logsBloom`, `parseReceipts`) before acceptance. Failed verification increments `verify_failed` and trips the peer's circuit breaker. |
| Partitioned peer reports healthy upstream dead | Local fresh success overrides peer cordon hints; active pods require `minPeerQuorum` (`2`) distinct peers before applying a peer cordon. Short `30s` TTL guarantees automatic self-healing. |
| Large cluster (`N = 50+` pods) | Automatic switch from direct fan-out to bounded fanout-`k` (`k=6`) gossip with message-ID LRU dedup keeps per-pod network and CPU `O(1)`. |
| Unencrypted / untrusted network | Optional TLS/mTLS (TLS 1.3 minimum, keeping Go's default hybrid post-quantum key exchange) and/or bearer token built into `direct` transport; zero-config compatibility with Linkerd / Istio mTLS when running in Kubernetes. |
| No direct pod-to-pod networking possible | Switch `mesh.transport.driver: "redis"` to reuse the exact same pipelines over Redis. |
