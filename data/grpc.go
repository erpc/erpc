package data

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blockchain-data-standards/manifesto/evm"
	"github.com/bytedance/sonic"
	"github.com/erpc/erpc/clients"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	grpcmd "google.golang.org/grpc/metadata"
)

const GrpcDriverName = "grpc"

// grpcUnsupportedTagTTL bounds how long GrpcConnector remembers a server-returned
// ErrEndpointUnsupported for a (networkId, method, blockTag) tuple before
// re-probing. Variable so tests run fast.
var grpcUnsupportedTagTTL = 10 * time.Minute

type grpcUnsupportedTagKey struct {
	networkId string
	method    string
	tag       string
}

// GrpcConnector implements a read-through connector backed by BDS gRPC servers.
// It is read-only: Set/Delete/List/Lock/Watch/Publish are no-ops or unsupported.
// It bootstraps from an endpoint that returns a list of gRPC server URLs.
// Each server is probed for chainId to map it to a network.
// A background poller tracks the earliest/latest/finalized block per network:
// earliest powers fast-miss rejection in Get, while each block's number and
// timestamp are exported as gauges so operators can observe how far the
// read-through cache trails each network's head.
type GrpcConnector struct {
	id     string
	logger *zerolog.Logger

	appCtx context.Context
	mu     sync.RWMutex
	// networkId -> single client
	clientByNetwork map[string]clients.GrpcBdsClient
	// networkId -> its client's server, host:port
	serverByNetwork map[string]string
	// earliest/finalized block number per network (0 if unknown)
	earliestByNetwork  map[string]uint64
	finalizedByNetwork map[string]uint64
	// latest block per network, number and timestamp in lockstep (see recordLatest)
	latestByNetwork map[string]latestBlock
	// cached (networkId, method, blockTag) server-unsupported refusals
	hasUnsupportedTags atomic.Bool
	unsupportedTags    map[grpcUnsupportedTagKey]time.Time
	// headers to apply to all clients
	headers map[string]string
	// flattened key/value metadata pairs attached only on cache Get() calls
	getHeaderPairs []string
	initializer    *util.Initializer
	getTimeout     time.Duration
}

var _ Connector = (*GrpcConnector)(nil)
var _ CacheHeadReporter = (*GrpcConnector)(nil)

// supportedMethods is a fast allowlist for methods served by gRPC BDS.
var supportedMethods = map[string]struct{}{
	"eth_getBlockByNumber":      {},
	"eth_getBlockByHash":        {},
	"eth_getHeaderByNumber":     {},
	"eth_getHeaderByHash":       {},
	"eth_getLogs":               {},
	"eth_getTransactionByHash":  {},
	"eth_getTransactionReceipt": {},
	"eth_getBlockReceipts":      {},
	"eth_chainId":               {},
	// eth_blockNumber has no native BDS gRPC method; Get derives it from the
	// latest block (see the translation in Get).
	"eth_blockNumber": {},
	// Served by the prism trace reader only; on a block/log reader these are
	// UNIMPLEMENTED, which the client maps to unsupported (a miss).
	"debug_traceBlockByNumber": {},
	"debug_traceBlockByHash":   {},
	"debug_traceTransaction":   {},
	"trace_block":              {},
	"eth_getBalance":           {},
	// SVM. Solana method names are unprefixed, so they cannot collide with the
	// eth_* entries above and one allowlist serves both architectures.
	"getBlock":           {},
	"getTransaction":     {},
	"getBlockTime":       {},
	"getBlocksWithLimit": {},
}

func NewGrpcConnector(
	ctx context.Context,
	logger *zerolog.Logger,
	id string,
	cfg *common.GrpcConnectorConfig,
) (*GrpcConnector, error) {
	if cfg == nil {
		return nil, fmt.Errorf("grpc connector requires config")
	}

	lg := logger.With().Str("connector", id).Logger()

	var servers []string
	// Prefer explicit servers if provided
	if len(cfg.Servers) > 0 {
		servers = append(servers, cfg.Servers...)
	}

	if cfg.Bootstrap != "" {
		var err error
		servers, err = fetchGrpcServers(ctx, &lg, cfg.Bootstrap)
		if err != nil {
			return nil, fmt.Errorf("bootstrap failed: %w", err)
		}
	}
	if len(servers) == 0 {
		lg.Warn().Msg("no gRPC servers provided or discovered")
	}

	gc := &GrpcConnector{
		id:                 id,
		logger:             &lg,
		appCtx:             ctx,
		clientByNetwork:    make(map[string]clients.GrpcBdsClient),
		serverByNetwork:    make(map[string]string),
		earliestByNetwork:  make(map[string]uint64),
		finalizedByNetwork: make(map[string]uint64),
		latestByNetwork:    make(map[string]latestBlock),
		unsupportedTags:    make(map[grpcUnsupportedTagKey]time.Time),
		headers:            map[string]string{},
		initializer:        util.NewInitializer(ctx, &lg, nil),
		getTimeout:         cfg.GetTimeout.Duration(),
	}
	if cfg.Headers != nil {
		for k, v := range cfg.Headers {
			gc.headers[k] = v
		}
	}
	if len(cfg.GetHeaders) > 0 {
		keys := make([]string, 0, len(cfg.GetHeaders))
		for k := range cfg.GetHeaders {
			if k != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		gc.getHeaderPairs = make([]string, 0, len(keys)*2)
		for _, k := range keys {
			gc.getHeaderPairs = append(gc.getHeaderPairs, strings.ToLower(k), cfg.GetHeaders[k])
		}
	}

	// Create one connect task per server and let the initializer handle retries
	var tasks []*util.BootstrapTask
	for _, s := range servers {
		serverURL := s
		tasks = append(tasks, util.NewBootstrapTask(
			fmt.Sprintf("grpc-connect/%s", serverURL),
			func(tctx context.Context) error {
				parsed, perr := url.Parse(serverURL)
				if perr != nil {
					gc.logger.Error().Err(perr).Str("server", serverURL).Msg("invalid gRPC server URL")
					return common.NewTaskFatal(perr)
				}
				cli, cerr := clients.NewGrpcBdsClient(gc.appCtx, &lg, "<cache>", nil, parsed, cfg.PoolSize, cfg.HealthCheckService)
				if cerr != nil {
					gc.logger.Warn().Err(cerr).Str("server", serverURL).Msg("failed to create gRPC client")
					return cerr
				}
				// This task is retried with backoff by the initializer, and every
				// attempt builds a fresh client with its own connection pool. A
				// client abandoned on any path below therefore leaks its
				// maintainLoop goroutine plus the callback-serializer and HTTP/2
				// goroutines of each pooled conn — roughly eight per attempt,
				// forever. A server whose chainId probe keeps failing leaks on
				// every retry, which is unbounded.
				//
				// Retained is set only where the client is handed to
				// clientByNetwork; every other exit closes it, including the
				// duplicate-server case that returns nil.
				retained := false
				defer func() {
					if retained {
						return
					}
					if sd, ok := cli.(clients.ShutdownableClient); ok {
						sd.Shutdown()
					}
				}()
				// Apply headers and opt-in user-id forwarding
				if len(gc.headers) > 0 {
					cli.SetHeaders(gc.headers)
				}
				if cfg.ForwardUserId {
					if fwd, ok := cli.(interface{ SetForwardUserId(bool) }); ok {
						fwd.SetForwardUserId(true)
					}
				}
				// Identity is either asserted by config or probed. Probing is
				// EVM-only: it costs a round trip, and it is the thing that
				// arms the per-request chainId assertion, so it is kept as the
				// default wherever a chain id exists.
				var networkId string
				if cfg.NetworkId != "" {
					networkId = cfg.NetworkId
				} else {
					// Probe chainId with a short timeout derived from task context
					probeCtx, cancel := context.WithTimeout(tctx, 5*time.Second)
					defer cancel()
					nrq := common.NewNormalizedRequestFromJsonRpcRequest(common.NewJsonRpcRequest("eth_chainId", nil))
					resp, rerr := cli.SendRequest(probeCtx, nrq)
					if rerr != nil {
						gc.logger.Warn().Err(rerr).Str("server", serverURL).Msg("chainId probe failed")
						return rerr
					}
					jrr, jerr := resp.JsonRpcResponse(probeCtx)
					if jerr != nil || jrr == nil {
						gc.logger.Warn().Err(jerr).Str("server", serverURL).Msg("chainId response parse failed")
						if jerr != nil {
							return jerr
						}
						return fmt.Errorf("empty chainId response")
					}
					var chainHex string
					if err := common.SonicCfg.Unmarshal(jrr.GetResultBytes(), &chainHex); err != nil || chainHex == "" {
						gc.logger.Warn().Err(err).Str("server", serverURL).Msg("invalid chainId result")
						if err != nil {
							return err
						}
						return fmt.Errorf("invalid chainId")
					}
					// normalize to network id
					uval, _ := evm.HexToUint64(chainHex)
					networkId = util.EvmNetworkId(int64(uval))
					// Arm chain-identity enforcement with the probed chainId:
					// from here on every request to this server carries the
					// chainId assertion and the client's pool maintainer keeps
					// re-verifying the connections — the bootstrap probe alone
					// cannot catch an endpoint that gets cross-wired LATER
					// (stale DNS / reused address answering for another
					// chain). Narrow assertion: the method is intentionally
					// not on the GrpcBdsClient interface.
					//
					// There is no equivalent for a configured networkId: with
					// nothing to assert per request, a cross-wired SVM server
					// stays undetected. That is the cost of static binding.
					if armer, ok := cli.(interface{ SetExpectedChainId(uint64) }); ok {
						armer.SetExpectedChainId(uval)
					}
				}
				gc.mu.Lock()
				defer gc.mu.Unlock()
				if existing := gc.clientByNetwork[networkId]; existing != nil {
					gc.logger.Error().Str("server", serverURL).Str("networkId", networkId).Msg("duplicate gRPC server for network detected; ignoring")
					return nil
				}
				gc.clientByNetwork[networkId] = cli
				gc.serverByNetwork[networkId] = parsed.Host
				retained = true
				gc.logger.Info().Str("server", serverURL).Str("networkId", networkId).Msg("gRPC client initialized for network")
				return nil
			},
		))
	}
	if len(tasks) > 0 {
		if err := gc.initializer.ExecuteTasks(ctx, tasks...); err != nil {
			lg.Error().Err(err).Interface("status", gc.initializer.Status()).Msg("failed to initialize gRPC clients on first attempt (will keep retrying in the background)")
		}
	}

	// Start background poller for per-network block heads (earliest/latest/finalized)
	go gc.startBlockHeadPoller(ctx)

	return gc, nil
}

func (g *GrpcConnector) Id() string { return g.id }

// latestBlock is a network's latest block as last observed: its number and unix timestamp
// (seconds), 0 when unknown.
type latestBlock struct {
	number    uint64
	timestamp int64
}

// CacheLatestBlock reports the number and unix timestamp (seconds) of the latest block this
// read-through cache last observed for networkId (by the background head poller or
// RefreshLatestBlock), and whether it is known. Implements CacheHeadReporter so the realtime cache
// age guard can be enforced for responses that carry no block timestamp of their own, and so a
// network can follow this cache's head.
func (g *GrpcConnector) CacheLatestBlock(networkId string) (int64, int64, bool) {
	g.mu.RLock()
	b := g.latestByNetwork[networkId]
	g.mu.RUnlock()
	return int64(b.number), b.timestamp, b.timestamp > 0
}

// RefreshLatestBlock fetches networkId's latest block now, records it, and returns the fetched
// result and the request's send time. EVM only, like the background poller; a network without a
// client, or a failed fetch, records nothing and returns nil.
func (g *GrpcConnector) RefreshLatestBlock(ctx context.Context, networkId string) ([]byte, time.Time) {
	if !strings.HasPrefix(networkId, "evm:") {
		return nil, time.Time{}
	}
	g.mu.RLock()
	cli := g.clientByNetwork[networkId]
	g.mu.RUnlock()
	if cli == nil {
		return nil, time.Time{}
	}
	sent := time.Now()
	block, num, ts, ok := g.fetchTaggedBlock(ctx, networkId, cli, "latest")
	if !ok {
		return nil, time.Time{}
	}
	g.recordLatest(networkId, num, ts)
	return block, sent
}

func (g *GrpcConnector) isTagUnsupported(networkId, method, tag string, now time.Time) bool {
	if tag == "" || !g.hasUnsupportedTags.Load() {
		return false
	}
	g.mu.RLock()
	until, ok := g.unsupportedTags[grpcUnsupportedTagKey{networkId: networkId, method: method, tag: tag}]
	g.mu.RUnlock()
	return ok && now.Before(until)
}

func (g *GrpcConnector) noteTagUnsupported(networkId, method, tag string, now time.Time) {
	if networkId == "" || method == "" || tag == "" {
		return
	}
	g.mu.Lock()
	if g.unsupportedTags == nil {
		g.unsupportedTags = make(map[grpcUnsupportedTagKey]time.Time, 8)
	}
	g.unsupportedTags[grpcUnsupportedTagKey{networkId: networkId, method: method, tag: tag}] = now.Add(grpcUnsupportedTagTTL)
	g.hasUnsupportedTags.Store(true)
	g.mu.Unlock()
}

func (g *GrpcConnector) noteTagSupported(networkId, method, tag string) {
	if tag == "" || !g.hasUnsupportedTags.Load() {
		return
	}
	k := grpcUnsupportedTagKey{networkId: networkId, method: method, tag: tag}
	g.mu.RLock()
	_, ok := g.unsupportedTags[k]
	g.mu.RUnlock()
	if !ok {
		return
	}
	g.mu.Lock()
	delete(g.unsupportedTags, k)
	if len(g.unsupportedTags) == 0 {
		g.hasUnsupportedTags.Store(false)
	}
	g.mu.Unlock()
}

// CacheServer is the host:port of the server networkId's client dials, "" before one serves it.
func (g *GrpcConnector) CacheServer(networkId string) string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.serverByNetwork[networkId]
}

// recordLatest stores networkId's latest block and its gauges. The timestamp is stored with the
// number even when it is 0/unknown, so the reported head timestamp always belongs to the reported
// number: keeping a previous ts after the number advances would judge an advanced head by an
// older block's time, while 0 makes CacheLatestBlock report "unknown" and the realtime guard fail
// open.
func (g *GrpcConnector) recordLatest(networkId string, num uint64, ts int64) {
	g.mu.Lock()
	g.latestByNetwork[networkId] = latestBlock{number: num, timestamp: ts}
	g.mu.Unlock()
	lbl := common.NetworkAlias(networkId)
	telemetry.MetricCacheConnectorLatestBlockNumber.WithLabelValues(g.id, lbl).Set(float64(num))
	if ts > 0 {
		telemetry.MetricCacheConnectorLatestBlockTimestamp.WithLabelValues(g.id, lbl).Set(float64(ts))
	}
}

func (g *GrpcConnector) Get(ctx context.Context, index, partitionKey, rangeKey string, metadata interface{}) ([]byte, error) {
	span := trace.SpanFromContext(ctx)

	// Expect metadata to be *common.NormalizedRequest
	req, ok := metadata.(*common.NormalizedRequest)
	if !ok || req == nil {
		span.SetAttributes(attribute.String("grpc.skip_reason", "no_request_metadata"))
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
	}
	method, _ := req.Method()
	if method == "" {
		span.SetAttributes(attribute.String("grpc.skip_reason", "empty_method"))
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
	}
	if _, supported := supportedMethods[method]; !supported {
		span.SetAttributes(
			attribute.String("grpc.skip_reason", "unsupported_method"),
			attribute.String("grpc.method", method),
		)
		return nil, nil // fast skip
	}
	if err := g.checkReady(); err != nil {
		span.SetAttributes(attribute.String("grpc.skip_reason", "not_ready"))
		return nil, err
	}
	networkId := req.NetworkId()
	g.mu.RLock()
	cli := g.clientByNetwork[networkId]
	earliest := g.earliestByNetwork[networkId]
	g.mu.RUnlock()
	if cli == nil {
		span.SetAttributes(
			attribute.String("grpc.skip_reason", "no_client_for_network"),
			attribute.String("grpc.network_id", networkId),
		)
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
	}

	// Fast reject if request block number is before earliest known
	if bni := req.EvmBlockNumber(); bni != nil && earliest > 0 {
		if bn, ok := bni.(uint64); ok && bn < earliest {
			span.SetAttributes(
				attribute.String("grpc.skip_reason", "block_before_earliest"),
				attribute.Int64("grpc.block_number", int64(bn)),
				attribute.Int64("grpc.earliest_block", int64(earliest)),
			)
			return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
		}
	}

	// Apply per-request timeout if the existing deadline is longer or absent
	callCtx := ctx
	if g.getTimeout > 0 {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > g.getTimeout {
			var cancel context.CancelFunc
			callCtx, cancel = context.WithTimeout(ctx, g.getTimeout)
			defer cancel()
		}
	}
	if len(g.getHeaderPairs) > 0 {
		callCtx = grpcmd.AppendToOutgoingContext(callCtx, g.getHeaderPairs...)
	}

	// The backing reader has no eth_blockNumber RPC; derive it from the latest
	// block. Read getBlockByNumber("latest") and return just its number in the
	// eth_blockNumber result shape (a quoted hex string). Freshness is enforced
	// by the cache layer's realtime gate via the connector's reported head.
	if method == "eth_blockNumber" {
		_, num, _, ok := g.fetchTaggedBlock(callCtx, networkId, cli, "latest")
		if !ok {
			span.SetAttributes(attribute.String("grpc.skip_reason", "latest_block_unavailable"))
			return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
		}
		span.SetAttributes(attribute.String("grpc.result", "success_block_number"))
		return []byte(fmt.Sprintf("\"0x%x\"", num)), nil
	}

	wireTag := ""
	if strings.HasPrefix(networkId, "evm:") {
		wireTag = common.EvmWireBlockTagDefault(callCtx, req)
	}
	if wireTag != "" && g.isTagUnsupported(networkId, method, wireTag, time.Now()) {
		span.SetAttributes(
			attribute.String("grpc.skip_reason", "unsupported_block_tag"),
			attribute.String("grpc.block_tag", wireTag),
		)
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
	}

	resp, err := cli.SendRequest(callCtx, req)
	if err != nil || resp == nil {
		if err != nil {
			span.SetAttributes(attribute.String("grpc.send_error", common.ErrorSummary(err)))
			if wireTag != "" && common.IsServerUnsupportedError(err) {
				g.noteTagUnsupported(networkId, method, wireTag, time.Now())
			}
		} else {
			span.SetAttributes(attribute.String("grpc.send_result", "nil_response"))
		}
		// The reader refuses what it does not support or does not hold
		// (UNIMPLEMENTED, NOT_FOUND, OUT_OF_RANGE): map to ErrRecordNotFound so
		// attempt metrics record `not_found` and the breaker counts the timely
		// miss as a success rather than ignoring an error.
		if common.HasErrorCode(err, common.ErrCodeEndpointUnsupported, common.ErrCodeEndpointMissingData) {
			return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
		}
		return nil, err
	}
	if wireTag != "" {
		g.noteTagSupported(networkId, method, wireTag)
	}
	jrr, err := resp.JsonRpcResponse(callCtx)
	if err != nil || jrr == nil {
		span.SetAttributes(attribute.String("grpc.parse_result", "nil_or_error"))
		return nil, common.NewErrRecordNotFound(partitionKey, rangeKey, GrpcDriverName)
	}
	resultBytes := jrr.GetResultBytes()
	span.SetAttributes(
		attribute.String("grpc.result", "success"),
		attribute.Int("grpc.result_bytes", len(resultBytes)),
	)
	return resultBytes, nil
}

func (g *GrpcConnector) startBlockHeadPoller(ctx context.Context) {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.pollBlockHeadsOnce(ctx)
		}
	}
}

// pollBlockHeadsOnce refreshes the earliest, latest, and finalized block per
// network from the backing gRPC servers. earliest also feeds fast-miss rejection
// in Get; each block's number and timestamp are reported as gauges so operators
// can observe how far the read-through cache trails each network's head. Each tag
// is best-effort: a failed/unparsable response leaves the prior value (and its
// gauges) untouched rather than zeroing them on a transient error. The block
// timestamp gauge is only set when present (>0).
func (g *GrpcConnector) pollBlockHeadsOnce(ctx context.Context) {
	g.mu.RLock()
	// snapshot to avoid holding lock during RPCs
	snapshot := make(map[string]clients.GrpcBdsClient)
	for nid, cli := range g.clientByNetwork {
		if cli != nil {
			snapshot[nid] = cli
		}
	}
	g.mu.RUnlock()

	for nid, cli := range snapshot {
		// The head poller speaks EVM: fetchTaggedBlock issues
		// eth_getBlockByNumber("earliest"/"latest"/"finalized"), which a
		// Solana BDS server answers Unimplemented. Polling it would be three
		// wasted round trips per interval, forever, for values that stay
		// unknown either way.
		//
		// Consequence worth knowing: earliest stays 0, so the fast-miss
		// rejection in Get never fires for SVM (it is keyed on
		// EvmBlockNumber anyway), and CacheLatestBlock reports unknown,
		// so the realtime age guard fails open. Only cache SVM
		// methods under a finalized policy until there is a slot-aware
		// poller (BDA-3111).
		if !strings.HasPrefix(nid, "evm:") {
			continue
		}
		// Label metrics by the network alias (e.g. "arbitrum-one") so they line up
		// with every other metric; fall back to the raw networkId when no alias is
		// configured. Internal map keys stay keyed by networkId.
		lbl := common.NetworkAlias(nid)
		if _, num, ts, ok := g.fetchTaggedBlock(ctx, nid, cli, "earliest"); ok {
			g.mu.Lock()
			g.earliestByNetwork[nid] = num
			g.mu.Unlock()
			telemetry.MetricCacheConnectorEarliestBlockNumber.WithLabelValues(g.id, lbl).Set(float64(num))
			if ts > 0 {
				telemetry.MetricCacheConnectorEarliestBlockTimestamp.WithLabelValues(g.id, lbl).Set(float64(ts))
			}
		}

		if _, num, ts, ok := g.fetchTaggedBlock(ctx, nid, cli, "latest"); ok {
			g.recordLatest(nid, num, ts)
		}

		if _, num, ts, ok := g.fetchTaggedBlock(ctx, nid, cli, "finalized"); ok {
			g.mu.Lock()
			g.finalizedByNetwork[nid] = num
			g.mu.Unlock()
			telemetry.MetricCacheConnectorFinalizedBlockNumber.WithLabelValues(g.id, lbl).Set(float64(num))
			if ts > 0 {
				telemetry.MetricCacheConnectorFinalizedBlockTimestamp.WithLabelValues(g.id, lbl).Set(float64(ts))
			}
		}
	}
}

// fetchTaggedBlock requests a block by tag ("earliest"/"latest"/"finalized") from
// a single gRPC client and returns its eth_getBlockByNumber result, number and
// unix timestamp (seconds). ok is false when the call fails or the result has no
// parsable block number; timestamp is best-effort and may be 0 even when ok is
// true.
func (g *GrpcConnector) fetchTaggedBlock(ctx context.Context, networkId string, cli clients.GrpcBdsClient, tag string) (block []byte, number uint64, timestamp int64, ok bool) {
	if g.isTagUnsupported(networkId, "eth_getBlockByNumber", tag, time.Now()) {
		return nil, 0, 0, false
	}
	jr := common.NewJsonRpcRequest("eth_getBlockByNumber", []interface{}{tag, false})
	nrq := common.NewNormalizedRequestFromJsonRpcRequest(jr)
	resp, err := cli.SendRequest(ctx, nrq)
	if err != nil || resp == nil {
		if common.IsServerUnsupportedError(err) {
			g.noteTagUnsupported(networkId, "eth_getBlockByNumber", tag, time.Now())
		}
		return nil, 0, 0, false
	}
	g.noteTagSupported(networkId, "eth_getBlockByNumber", tag)
	jrr, err := resp.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		return nil, 0, 0, false
	}
	result := jrr.GetResultBytes()
	numStr := parseBlockField(result, "number")
	if numStr == "" {
		return nil, 0, 0, false
	}
	num, err := evm.HexToUint64(numStr)
	if err != nil {
		return nil, 0, 0, false
	}
	if tsStr := parseBlockField(result, "timestamp"); tsStr != "" {
		if v, terr := common.HexToInt64(tsStr); terr == nil {
			timestamp = v
		}
	}
	return result, num, timestamp, true
}

// parseBlockField extracts a top-level string field (e.g. "number" or
// "timestamp") from a JSON block result. Returns "" when absent or unparsable.
func parseBlockField(b []byte, field string) string {
	if len(b) == 0 {
		return ""
	}
	node, err := sonic.Get(b, field)
	if err == nil {
		v, _ := node.String()
		return v
	}
	return ""
}

func fetchGrpcServers(ctx context.Context, logger *zerolog.Logger, endpoint string) ([]string, error) {
	// Simple HTTP GET that returns a JSON array of URLs or newline separated text
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var arr []string
	if err := common.SonicCfg.Unmarshal(body, &arr); err == nil && len(arr) > 0 {
		return arr, nil
	}
	// Fallback to newline separated
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			out = append(out, l)
		}
	}
	logger.Debug().Strs("servers", out).Msg("discovered gRPC cache servers")
	return out, nil
}

// ReadOnly implements ReadOnlyConnector: the gRPC connector only reads, so cache policies on it
// never select it for writes.
func (g *GrpcConnector) ReadOnly() bool { return true }

func (g *GrpcConnector) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	// no-op for read-only connector
	return fmt.Errorf("grpc connector is read-only")
}

func (g *GrpcConnector) Delete(ctx context.Context, partitionKey, rangeKey string) error {
	return fmt.Errorf("grpc connector is read-only")
}

func (g *GrpcConnector) List(ctx context.Context, index string, limit int, paginationToken string) ([]KeyValuePair, string, error) {
	return nil, "", fmt.Errorf("grpc connector is does not support List")
}

func (g *GrpcConnector) Lock(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error) {
	return nil, fmt.Errorf("grpc connector is read-only")
}

func (g *GrpcConnector) WatchCounterInt64(ctx context.Context, key string) (<-chan CounterInt64State, func(), error) {
	ch := make(chan CounterInt64State)
	return ch, func() {}, fmt.Errorf("grpc connector does not support WatchCounterInt64")
}

func (g *GrpcConnector) PublishCounterInt64(ctx context.Context, key string, value CounterInt64State) error {
	return fmt.Errorf("grpc connector does not support PublishCounterInt64")
}

func (g *GrpcConnector) checkReady() error {
	if g.initializer == nil {
		return fmt.Errorf("initializer not set")
	}
	g.mu.RLock()
	empty := len(g.clientByNetwork) == 0
	g.mu.RUnlock()
	if empty {
		return fmt.Errorf("no gRPC clients initialized")
	}
	return nil
}

// DeleteByPattern is unsupported on the read-only gRPC connector.
func (g *GrpcConnector) DeleteByPattern(ctx context.Context, opts PatternDeleteOpts) (int64, int64, error) {
	_ = ctx
	_ = opts
	return 0, 0, fmt.Errorf("grpc connector: %w", ErrPatternDeleteUnsupported)
}
