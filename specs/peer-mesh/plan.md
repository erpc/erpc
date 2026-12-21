# Generic Peer Mesh — Implementation Plan

Spec: [feature.md](feature.md).

## Slice Breakdown & Verification Order

Each slice lands as a self-contained, reviewable commit on `feat/peer-mesh` with targeted unit + integration tests before moving to the next slice.

### Slice 0 — Design Specification (this commit)
- `specs/peer-mesh/feature.md`
- `specs/peer-mesh/plan.md`

### Slice 1 — Core Generic `mesh` Package + Discovery + Transports + Config Wiring
1. **`mesh/discovery/`**:
   - `types.go`: `Peer`, `Discoverer` interface.
   - `static.go`: Static peer list driver.
   - `dns.go`: Periodic A/AAAA and SRV resolver with self-filtering.
   - `kubernetes.go`: Lightweight stdlib `net/http` EndpointSlice watcher/lister using in-cluster SA token & CA cert (zero `k8s.io/client-go` dependency).
   - `discovery_test.go`: Unit tests for static, DNS (custom resolver), and Kubernetes EndpointSlice mock API server.
2. **`mesh/transport/`**:
   - `types.go`: `Scope`, `Message`, `StoreGetter`, `StorePutter`, `Transport` interface.
   - `hrw.go`: Zero-RTT Rendezvous Hashing (`HRW`) with region/zone locality sorting.
   - `breaker.go`: Per-peer circuit breaker (`threshold`, `cooldown`, half-open probe).
   - `direct/`: HTTP/2 (`h2c` + TLS) server & client pool (`/mesh/v1/info`, `/mesh/v1/push`, `/mesh/v1/kv/{ns}/{key}`), zstd compression, optional bearer token auth, non-blocking per-peer push queue, `<= 20` direct fan-out + `> 20` fanout-`k` gossip with LRU dedup.
   - `redis/`: Adapter wrapping `data.RedisConnector` implementing `Transport` so `redis` is a drop-in secondary transport.
   - Tests: `hrw_test.go`, `breaker_test.go`, `direct/direct_test.go` (multi-node in-process HTTP/2 mesh, auth, zstd, peer crash/slow failover `<= 5ms`, gossip dedup, region vs global scoping), `redis/redis_test.go`.
3. **`mesh/`**:
   - `mesh.go`: Generic `Mesh`, `Topic[T]`, `Store[V]`, `Lease` primitives + Prometheus metrics (`telemetry/metrics.go`).
   - `shared_state.go`: `SharedStateRegistry` + `HeadMeshRegistry` bridge over `mesh.Mesh` so `direct` transport replaces Redis cleanly for state pollers and shared counters.
   - `factory.go`: `NewFromConfig(ctx, logger, cfg)` constructing discovery + transport + `Mesh`.
4. **Config & Lifecycle Wiring**:
   - `common/config.go`, `common/defaults.go`, `common/validation.go`: `MeshConfig` and sub-structs (`MeshDiscoveryConfig`, `MeshTransportConfig`, `MeshPipelinesConfig`).
   - `erpc/erpc.go`, `erpc/init.go`: Initialize `mesh.Mesh` when `cfg.Mesh.IsEnabled()`, wire `mesh.SharedStateRegistry` when no external `sharedState` connector is configured, gracefully shut down on `appCtx.Done()`.

### Slice 2 — Chain Tracker Held-Answer Reads & Shared Zstd Receipt Store
1. **`architecture/evm/chain_receipts.go` & `architecture/evm/chain_tracker.go`**:
   - Add bounded `txIndex` (`txHash -> blockHash`) populated on `holdReceipts` (full receipts only) and evicted in `evictReceipts`.
   - Export safe read helpers on `ChainTracker`:
     - `HeldBlockReceipts(ctx, blockRefOrHash) (raw json.RawMessage, source string, ok bool)`
     - `HeldTxReceipt(ctx, txHash) (raw json.RawMessage, ok bool)`
     - `HeldLogs(ctx, filter *logfilter.LogsFilter) (raw json.RawMessage, source string, ok bool)` (supports `blockHash` and concrete `[fromBlock..toBlock]`; uses `bloomGate.provesNoLogs` + local `heldReceipts` + bounded `<= 5ms` peer pull-on-miss; never returns partial ranges).
   - Register `ChainTracker` receipt provider with `mesh.Store` (`chain/receipts`) + `< 128B` availability hint `mesh.Topic` (`chain/receipts/avail`), enforcing full local `parseReceipts` + `logsBloom` verification on every peer-fetched receipt before accepting or serving!
   - Hook `ChainTracker.runJob` to try verified peer `mesh.Store.Get` (`<= 5ms`) before launching vendor `eth_getBlockReceipts` sweep.
2. **`erpc/networks.go` & `erpc/network_tracker_answers.go`**:
   - Wire held-answer lookup in `Network.Forward` right before `cacheDal.Get` (respecting `skipCacheRead`, consensus, `use-upstream` lane selector, static responses, and internal tracker requests).
   - Record `erpc_tracker_held_answer_total` metric.
3. **Tests**:
   - Single-pod held-answer tests (`eth_getBlockReceipts`, `eth_getTransactionReceipt`, `eth_getLogs` by `blockHash` and range, bloom-empty proof, partial-range fallthrough, skip-cache fallthrough, consensus fallthrough).
   - Multi-pod mesh receipt sharing tests (Pod B serves Pod A's fetched receipts via `direct` mesh with 0 vendor calls; corrupted peer payload rejected by local bloom/hash check; dead/slow peer times out in `<= 5ms` and falls through to vendor cleanly).

### Slice 3 — Unified State Pollers over Generic Mesh
1. **EVM `latest` + `finalized` pollers (`architecture/evm/head_mesh.go`, `architecture/evm/evm_state_poller.go`)**:
   - Support running EVM `latest` Head Mesh directly over `mesh.Mesh` (`direct` OR `redis` transport) while retaining 100% backward compatibility with `database.sharedState.headMesh`.
   - Add `finalized` head sharing (`poller/evm/finalized` `Topic` + `Lease`) with trust-before-skip fallback so `N` pods do `1` finalized poll per upstream.
2. **SVM slot & ledger floor sharing (`architecture/svm/svm_state_poller.go`)**:
   - Add `poller/svm/slot` `Topic` + `Lease` sharing `processedSlot`, `finalizedSlot`, and `firstAvailableSlot` across peers (feeding existing `SuggestLatestSlot` / `SuggestFinalizedSlot` external-slot gates).
3. **Poll-on-demand heartbeats (`erpc/networks.go`, `architecture/evm/chain_tracker.go`)**:
   - Broadcast throttled (`30s`) `poller/demand` heartbeats so active networks warm new pods immediately while idle networks remain quiet.
4. **Tests**:
   - 3-pod in-process `direct` mesh test (zero Redis!) verifying ~66% reduction in EVM latest polls, EVM finalized polls, and SVM slot polls, plus immediate follower fallback when leader is killed.

### Slice 4 — Async Upstream Health & Cordon Hints
1. **`health/tracker.go` & `health/mesh_hints.go`**:
   - Export snapshot/callback hooks for availability/punishment cordons, `IsHeadBenched`, and recent local upstream success timestamps.
   - Implement `MeshHealthBridge` subscribing/publishing compact batched hints on `mesh.Topic` (`health/hints`) every `1s` + on cordon edge transitions.
   - Enforce anti-poisoning rules: TTL expiration, local-fresh-success override, `minPeerQuorum` for warm pods, immediate warmup for cold pods.
2. **`erpc/evm_routing_memory.go`**:
   - Share deterministic learned `eth_getLogs` max block-range caps via `health/hints`.
3. **Tests**:
   - Cold-pod warmup test (Pod B learns Pod A's cordoned upstream & learned `getLogs` cap within `< 100ms` without hitting bad upstream).
   - Partitioned-peer anti-poisoning test (1 faulty peer claiming a healthy upstream is cordoned cannot cordon it on warm peers or peers with local fresh success).

### Slice 5 — Multi-Pod Local Live Benchmark on Real Public Endpoints
- Run a reproducible multi-pod benchmark harness spinning up 3 real `erpc` instances (`standalone` vs `direct` P2P mesh vs `redis` mesh) against public EVM endpoints:
  - Measure total upstream RPC calls (head polls, finalized polls, tracker receipt fetches, client `eth_getBlockReceipts`/`eth_getTransactionReceipt`/`eth_getLogs` reads).
  - Measure RSS memory, CPU, p50/p99 client latency, and peer-kill / injected-delay (`50ms` peer stall) worst-case failover latency (proving `<= 5ms` overhead and `0` client errors).
- Record exact benchmark numbers and prepare PR for review.
