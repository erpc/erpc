package clients

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic/encoder"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	wsWriteWait       = 10 * time.Second
	wsReconnectMin    = 1 * time.Second
	wsReconnectMax    = 30 * time.Second
	wsReconnectFactor = 2.0
)

// Liveness windows: a connection with no pong or data frame for wsPongWait
// is torn down and re-dialed, since a half-open connection would otherwise
// block reads forever while pings keep "succeeding" into a buffer. Two
// pings fit in the window. A request that times out shortens the window
// to wsProbeWait and pings: a live peer answers well within it, and a
// half-open one fails its pending requests over seconds after the
// timeout, not at the end of wsPongWait. Vars so tests can shorten them.
var (
	wsPingInterval = 30 * time.Second
	wsPongWait     = 75 * time.Second
	wsProbeWait    = 5 * time.Second
)

// WsJsonRpcClient implements ClientInterface for WebSocket-based JSON-RPC upstream connections.
type WsJsonRpcClient struct {
	Url     *url.URL
	headers http.Header

	projectId string
	upstream  common.Upstream
	appCtx    context.Context
	logger    *zerolog.Logger

	pingInterval time.Duration
	pongWait     time.Duration
	probeWait    time.Duration

	// Connection state. Only readLoop replaces or tears down conn (besides
	// the initial dial and shutdown); the dial itself runs without connMu so
	// requests never wait on a handshake.
	connMu      sync.Mutex
	conn        *websocket.Conn
	connectedAt time.Time
	// epoch identifies the current connection (0 while disconnected);
	// written under connMu, epochs counts connections ever installed.
	epoch  atomic.Uint64
	epochs uint64
	// probing is the connection whose liveness probe is armed; a frame or
	// pong on it disarms it. Later timeouts on it never re-arm the probe,
	// so a stream of them cannot push the probe's deadline back.
	probing atomic.Pointer[websocket.Conn]

	// Write synchronization (gorilla/websocket requires synchronized writes)
	writeMu sync.Mutex

	// Pending request tracking: wire id -> request. Whoever deletes an
	// entry owns it, so duplicate responses are dropped.
	pendingMu sync.Mutex
	pending   map[string]*wsPending

	// Subscription notification callbacks: upstreamSubID -> handler, for
	// the current connection only (ids are connection-scoped).
	subHandlersMu sync.RWMutex
	subHandlers   map[string]func(params []byte)

	// Disconnect/reconnect callbacks, keyed by caller-supplied id so a
	// caller registering again replaces its callback.
	onDisconnectMu  sync.RWMutex
	onDisconnectCbs map[string]func()

	onReconnectMu  sync.RWMutex
	onReconnectCbs map[string]func()

	errorExtractor common.JsonRpcErrorExtractor

	// metricLabels are the labels the connectivity gauge was last set under.
	metricMu     sync.Mutex
	metricLabels []string

	// wireIDCounter generates the ids sent on the wire, so concurrent
	// requests with the same caller id don't collide in pending. The
	// caller's id is restored on the response.
	wireIDCounter atomic.Uint64

	// maxReadBytes caches the network's maxResponseBytes cap so readLoop
	// bounds every WebSocket frame (including frame #1 and subscription-only
	// connections) without buffering unbounded payloads.
	maxReadBytes atomic.Int64
}

// WsSubscription ties an eth_subscribe or eth_unsubscribe request to the
// connection it is scoped to. The client only sends these methods when the
// request context carries one (see WithWsSubscription): a subscription
// created by a routed request would have no owner to receive or cancel it.
type WsSubscription struct {
	// Handler receives the subscription's notifications (eth_subscribe
	// only). It is registered before the next frame is read, so nothing
	// sent right after the subscribe response is missed.
	Handler func(params []byte)
	// ID and Epoch are set when an eth_subscribe succeeds. eth_unsubscribe
	// must carry the Epoch of the subscription it cancels; it is not sent
	// once that connection is gone, since ids are reused across connections.
	ID    string
	Epoch uint64
}

type wsSubscriptionCtxKey struct{}

// WithWsSubscription returns ctx carrying sub for an eth_subscribe or
// eth_unsubscribe sent through SendRequest.
func WithWsSubscription(ctx context.Context, sub *WsSubscription) context.Context {
	return context.WithValue(ctx, wsSubscriptionCtxKey{}, sub)
}

type wsPending struct {
	ch chan *wsPendingResult
	// sub is set for eth_subscribe. If the caller gives up, the entry is
	// kept (abandoned, guarded by pendingMu) so a late success is
	// unsubscribed instead of leaked.
	sub       *WsSubscription
	abandoned bool
	maxBytes  int64
}

type wsPendingResult struct {
	message []byte
	err     error
}

type wsNotificationParams struct {
	Subscription string `json:"subscription"`
}

func NewWsJsonRpcClient(
	appCtx context.Context,
	logger *zerolog.Logger,
	projectId string,
	upstream common.Upstream,
	parsedUrl *url.URL,
	jsonRpcCfg *common.JsonRpcUpstreamConfig,
	extractor common.JsonRpcErrorExtractor,
) (ClientInterface, error) {
	headers := http.Header{}
	if jsonRpcCfg != nil {
		for k, v := range jsonRpcCfg.Headers {
			headers.Set(k, v)
		}
	}

	client := &WsJsonRpcClient{
		Url:             parsedUrl,
		headers:         headers,
		pingInterval:    wsPingInterval,
		pongWait:        wsPongWait,
		probeWait:       wsProbeWait,
		projectId:       projectId,
		upstream:        upstream,
		appCtx:          appCtx,
		logger:          logger,
		pending:         make(map[string]*wsPending),
		subHandlers:     make(map[string]func(params []byte)),
		onDisconnectCbs: make(map[string]func()),
		onReconnectCbs:  make(map[string]func()),
		errorExtractor:  extractor,
	}

	if capProvider, ok := upstream.(interface{ InitialMaxResponseBytes() int64 }); ok {
		if limit := capProvider.InitialMaxResponseBytes(); limit > 0 {
			client.maxReadBytes.Store(limit)
		}
	}

	if err := client.connect(); err != nil {
		// readLoop keeps re-dialing in the background.
		logger.Warn().Err(err).Str("url", util.RedactEndpoint(parsedUrl.String())).Msg("initial websocket connection failed, will retry in background")
	}

	go client.readLoop()
	go client.pingLoop()
	go func() {
		<-appCtx.Done()
		client.shutdown()
	}()

	return client, nil
}

func (c *WsJsonRpcClient) GetType() ClientType {
	return ClientTypeWsJsonRpc
}

// SetMaxResponseBytes seeds the connection-level WebSocket frame read cap
// from the network configuration before the first request or subscription
// runs, bounding frame #1 and subscription-only connections immediately.
func (c *WsJsonRpcClient) SetMaxResponseBytes(limit int64) {
	c.maxReadBytes.Store(limit)
}

func (c *WsJsonRpcClient) maxResponseBytesFor(req *common.NormalizedRequest) int64 {
	if req != nil {
		if nw := req.Network(); nw != nil {
			return nw.Config().MaxResponseBytesLimit()
		}
	}
	return c.maxReadBytes.Load()
}

func (c *WsJsonRpcClient) IsConnected() bool {
	return c.epoch.Load() != 0
}

// Epoch identifies the current connection, or is 0 while disconnected. It
// changes on every reconnect.
func (c *WsJsonRpcClient) Epoch() uint64 {
	return c.epoch.Load()
}

// Done is closed once the client has shut down for good.
func (c *WsJsonRpcClient) Done() <-chan struct{} { return c.appCtx.Done() }

// Reconnect closes connection epoch, if still current; readLoop then tears
// it down and re-dials, firing the disconnect and reconnect callbacks.
func (c *WsJsonRpcClient) Reconnect(epoch uint64) {
	c.connMu.Lock()
	conn := c.conn
	current := conn != nil && c.epoch.Load() == epoch
	c.connMu.Unlock()
	if current {
		_ = conn.Close()
	}
}

func (c *WsJsonRpcClient) SendRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	ctx, span := common.StartDetailSpan(ctx, "WsJsonRpcClient.SendRequest",
		trace.WithAttributes(
			attribute.String("upstream.id", c.upstream.Id()),
		),
	)
	defer span.End()

	startedAt := time.Now()

	jrReq, err := req.JsonRpcRequest()
	if err != nil {
		return nil, common.NewErrUpstreamRequest(
			err,
			c.upstream,
			req.NetworkId(),
			"",
			0, 0, 0, 0,
		)
	}

	wireID := c.wireIDCounter.Add(1)
	idKey := strconv.FormatUint(wireID, 10)

	// Serialize the JSON-RPC request with the rewritten wire id
	jrReq.RLock()
	originalID := jrReq.ID
	method := jrReq.Method
	requestBody, err := common.SonicCfg.Marshal(map[string]interface{}{
		"jsonrpc": jrReq.JSONRPC,
		"id":      wireID,
		"method":  method,
		"params":  common.WireParams(ctx, req, jrReq.Params),
	})
	jrReq.RUnlock()
	if err != nil {
		common.SetTraceSpanError(span, err)
		return nil, common.NewErrUpstreamRequest(
			err,
			c.upstream,
			req.NetworkId(),
			method,
			0, 0, 0, 0,
		)
	}

	reqMaxBytes := c.maxResponseBytesFor(req)
	pending := &wsPending{
		ch:       make(chan *wsPendingResult, 1),
		maxBytes: reqMaxBytes,
	}
	var unsubscribe *WsSubscription
	if method == "eth_subscribe" || method == "eth_unsubscribe" {
		sub, _ := ctx.Value(wsSubscriptionCtxKey{}).(*WsSubscription)
		if sub == nil {
			return nil, common.NewErrUpstreamRequestSkipped(
				fmt.Errorf("%s is scoped to the upstream connection and only sent by its subscription owner", method),
				c.upstream.Id(),
			)
		}
		if method == "eth_subscribe" {
			pending.sub = sub
		} else {
			unsubscribe = sub
		}
	}

	// Register under connMu so the entry belongs to exactly this conn:
	// teardown swaps conn and drains pending under the same lock.
	c.connMu.Lock()
	conn := c.conn
	stale := unsubscribe != nil && unsubscribe.Epoch != c.epoch.Load()
	if conn != nil && !stale {
		c.pendingMu.Lock()
		c.pending[idKey] = pending
		c.pendingMu.Unlock()
	}
	c.connMu.Unlock()

	if stale {
		// The subscription died with its connection; its id may since have
		// been reused on the new one.
		return nil, common.NewErrUpstreamRequestSkipped(errors.New("subscription's connection is already closed"), c.upstream.Id())
	}
	if conn == nil {
		// Re-dial in progress: fail fast so the request fails over.
		err := common.NewErrEndpointTransportFailure(c.Url, errors.New("websocket connection not established"))
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	if reqMaxBytes > 0 {
		c.maxReadBytes.Store(reqMaxBytes)
	}

	if err := c.writeToConn(conn, websocket.TextMessage, requestBody); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, idKey)
		c.pendingMu.Unlock()
		common.SetTraceSpanError(span, err)
		return nil, common.NewErrEndpointTransportFailure(c.Url, err)
	}

	c.logger.Debug().
		Str("host", c.Url.Host).
		RawJSON("request", requestBody).
		Msg("sent json rpc websocket request")

	// Wait for response. A caller that gives up after readLoop or teardown
	// already claimed the entry takes the result anyway: it is on its way,
	// and dropping it would strand a subscribe it created.
	var result *wsPendingResult
	select {
	case result = <-pending.ch:
	case <-ctx.Done():
		if c.abandonPending(idKey) {
			err := ctx.Err()
			if errors.Is(err, context.DeadlineExceeded) {
				err = common.NewErrEndpointRequestTimeout(time.Since(startedAt), err)
				// The write may block on a full send buffer; the caller
				// has waited long enough.
				go c.probe(conn)
			} else if errors.Is(err, context.Canceled) {
				err = common.NewErrEndpointRequestCanceled(err)
			}
			common.SetTraceSpanError(span, err)
			return nil, err
		}
		result = <-pending.ch
	case <-c.appCtx.Done():
		if c.abandonPending(idKey) {
			return nil, common.NewErrEndpointRequestCanceled(c.appCtx.Err())
		}
		result = <-pending.ch
	}
	if result.err != nil {
		common.SetTraceSpanError(span, result.err)
		return nil, result.err
	}
	if reqMaxBytes > 0 && int64(len(result.message)) > reqMaxBytes {
		tooLargeErr := common.NewErrEndpointResponseTooLarge(reqMaxBytes)
		common.SetTraceSpanError(span, tooLargeErr)
		return nil, tooLargeErr
	}
	nr := common.NewNormalizedResponse().
		WithRequest(req).
		WithBody(io.NopCloser(bytes.NewReader(result.message))).
		WithExpectedSize(len(result.message))
	// Restore the caller's original JSON-RPC id on the response.
	jrr, perr := nr.JsonRpcResponse(ctx)
	if perr == nil && jrr != nil {
		_ = jrr.SetID(originalID)
	}
	if err := classifyJsonRpcError(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nr, jrr, perr, c.errorExtractor, c.upstream); err != nil {
		common.SetTraceSpanError(span, err)
		return nr, err
	}
	return nr, nil
}

// abandonPending drops a request whose caller gave up. A subscribe stays
// registered so readLoop can cancel it if the upstream still creates it.
func (c *WsJsonRpcClient) abandonPending(idKey string) bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	p, ok := c.pending[idKey]
	if ok {
		if p.sub != nil {
			p.abandoned = true
		} else {
			delete(c.pending, idKey)
		}
	}
	return ok
}

// UnregisterSubscriptionHandler removes the handler of a subscription made
// on connection epoch. A no-op once that connection is gone: its handlers
// were dropped with it, and the id may be reused by the next connection.
func (c *WsJsonRpcClient) UnregisterSubscriptionHandler(upstreamSubID string, epoch uint64) {
	c.subHandlersMu.Lock()
	if c.epoch.Load() == epoch {
		delete(c.subHandlers, upstreamSubID)
	}
	c.subHandlersMu.Unlock()
}

// SetOnDisconnect sets the callback under id that runs when the connection
// drops, shutdown included.
func (c *WsJsonRpcClient) SetOnDisconnect(id string, callback func()) {
	c.onDisconnectMu.Lock()
	c.onDisconnectCbs[id] = callback
	c.onDisconnectMu.Unlock()
}

// SetOnReconnect sets the callback under id that runs after a reconnect.
func (c *WsJsonRpcClient) SetOnReconnect(id string, callback func()) {
	c.onReconnectMu.Lock()
	c.onReconnectCbs[id] = callback
	c.onReconnectMu.Unlock()
}

func (c *WsJsonRpcClient) connect() error {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	if c.Url.Scheme == "wss" {
		dialer.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
	}

	conn, _, err := dialer.DialContext(c.appCtx, c.Url.String(), c.headers)
	if err != nil {
		return err
	}

	// Every pong (here) and data frame (in readLoop) extends the liveness
	// deadline and disarms a probe. Frame size caps are enforced by
	// readMessageBounded after NextReader returns so frame #1 observes late
	// updates and oversized frames still expose a small prefix for attribution.
	_ = conn.SetReadDeadline(time.Now().Add(c.pongWait))
	conn.SetPongHandler(func(string) error {
		c.probing.CompareAndSwap(conn, nil)
		return conn.SetReadDeadline(time.Now().Add(c.pongWait))
	})

	c.connMu.Lock()
	if c.appCtx.Err() != nil {
		// shutdown already ran; don't install a connection behind it.
		c.connMu.Unlock()
		_ = conn.Close()
		return c.appCtx.Err()
	}
	c.conn = conn
	c.connectedAt = time.Now()
	c.epochs++
	c.epoch.Store(c.epochs)
	c.connMu.Unlock()
	c.setConnectedMetric()

	c.logger.Info().Str("url", util.RedactEndpoint(c.Url.String())).Msg("websocket connection established")
	return nil
}

// teardownConn closes conn, marks the client disconnected, fails every
// request pending on it and drops its subscription handlers.
func (c *WsJsonRpcClient) teardownConn(conn *websocket.Conn, cause error, limitPrefix []byte) {
	c.connMu.Lock()
	c.conn = nil
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]*wsPending)
	c.epoch.Store(0)
	c.pendingMu.Unlock()
	c.connMu.Unlock()

	if conn != nil {
		c.probing.CompareAndSwap(conn, nil)
		_ = conn.Close()
	}
	c.subHandlersMu.Lock()
	clear(c.subHandlers)
	c.subHandlersMu.Unlock()
	c.setConnectedMetric()

	if common.HasErrorCode(cause, common.ErrCodeEndpointResponseTooLarge) {
		sharedErr := common.NewErrEndpointTransportFailure(c.Url, common.ErrSharedResponseLimitExceeded)
		var attributedID string
		if len(limitPrefix) > 0 {
			if env, ok := scanTopLevelJSONObject(limitPrefix, true); ok {
				isSubNotification := env.methodCount == 1 && unquoteJSONString(env.methodRaw) == "eth_subscription"
				if !isSubNotification && env.idCount == 1 {
					if idKey, isNull, valid := parseExactWsIDKey(env.idRaw); valid && !isNull {
						attributedID = idKey
					}
				}
			}
		}
		// Require a positively identified wire ID to assign a terminal
		// ErrEndpointResponseTooLarge; unattributed read-limit teardowns
		// (e.g. trailing "id" or late subscription notification) always
		// deliver retryable ErrSharedResponseLimitExceeded so innocent callers
		// are never misattributed.
		for k, p := range pending {
			if attributedID != "" && k == attributedID && !p.abandoned {
				p.ch <- &wsPendingResult{err: cause}
			} else {
				p.ch <- &wsPendingResult{err: sharedErr}
			}
		}
		return
	}

	for _, p := range pending {
		p.ch <- &wsPendingResult{err: cause}
	}
}

// setConnectedMetric publishes the connectivity gauge. Labels are resolved
// on every publish (pingLoop republishes each tick) because the upstream's
// network label is assigned after the client is built; the series under
// the previous labels is deleted when they change.
func (c *WsJsonRpcClient) setConnectedMetric() {
	labels := []string{c.projectId, c.upstream.VendorName(), c.upstream.NetworkLabel(), c.upstream.Id()}

	c.metricMu.Lock()
	defer c.metricMu.Unlock()
	if c.metricLabels != nil && !slices.Equal(c.metricLabels, labels) {
		telemetry.MetricUpstreamWebsocketConnected.DeleteLabelValues(c.metricLabels...)
	}
	c.metricLabels = labels
	v := 0.0
	if c.IsConnected() {
		v = 1
	}
	telemetry.MetricUpstreamWebsocketConnected.WithLabelValues(labels...).Set(v)
}

// readLoop owns the connection lifecycle: it reads the current connection
// and, when there is none, re-dials with backoff. pingLoop only closes a
// broken connection, so a nil conn always has a re-dial behind it.
func (c *WsJsonRpcClient) readLoop() {
	backoff := wsReconnectMin
	for {
		if c.appCtx.Err() != nil {
			return
		}

		c.connMu.Lock()
		conn, connectedAt, epoch := c.conn, c.connectedAt, c.epoch.Load()
		c.connMu.Unlock()

		if conn == nil {
			// Always wait before dialing so a peer that accepts and then
			// immediately drops the connection can't drive a hot loop.
			wait := backoff/2 + rand.N(backoff/2+1) // #nosec G404 -- reconnect jitter, not security-sensitive
			backoff = min(time.Duration(float64(backoff)*wsReconnectFactor), wsReconnectMax)
			c.logger.Info().Dur("backoff", wait).Msg("attempting websocket reconnection")
			select {
			case <-time.After(wait):
			case <-c.appCtx.Done():
				return
			}
			if err := c.connect(); err != nil {
				c.logger.Warn().Err(err).Msg("websocket reconnection failed")
				continue
			}
			c.logger.Info().Msg("websocket reconnected successfully")
			c.fireCallbacks(&c.onReconnectMu, c.onReconnectCbs)
			continue
		}

		message, exceededLimit, limitPrefix, err := c.readMessageBounded(conn)
		if exceededLimit > 0 {
			if c.appCtx.Err() != nil {
				return
			}
			c.logger.Warn().Int64("maxResponseBytes", exceededLimit).Msg("websocket frame exceeded maxResponseBytes read limit, reconnecting")
			// The upstream peer is healthy and eRPC closed the socket intentionally
			// due to the local response cap; keep reconnect backoff at minimum so
			// repeated oversized client queries cannot escalate into a 30s outage.
			backoff = wsReconnectMin
			c.teardownConn(conn, common.NewErrEndpointResponseTooLarge(exceededLimit), limitPrefix)
			c.fireCallbacks(&c.onDisconnectMu, c.onDisconnectCbs)
			continue
		}
		if err != nil {
			if c.appCtx.Err() != nil {
				return
			}
			var netErr net.Error
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				c.logger.Info().Msg("websocket connection closed normally")
			} else if errors.As(err, &netErr) && netErr.Timeout() {
				c.logger.Warn().Err(err).Dur("pongWait", c.pongWait).
					Msg("websocket peer silent beyond liveness deadline, reconnecting")
			} else {
				c.logger.Warn().Err(err).Msg("websocket read error, will reconnect")
			}
			teardownErr := common.NewErrEndpointTransportFailure(c.Url, fmt.Errorf("websocket connection lost: %w", err))
			// Only a connection that outlived a liveness window resets the
			// backoff; one dropped right after the handshake keeps growing it.
			if time.Since(connectedAt) >= c.pongWait {
				backoff = wsReconnectMin
			}
			c.teardownConn(conn, teardownErr, nil)
			c.fireCallbacks(&c.onDisconnectMu, c.onDisconnectCbs)
			continue
		}

		c.probing.CompareAndSwap(conn, nil)
		_ = conn.SetReadDeadline(time.Now().Add(c.pongWait))

		c.handleMessage(message, epoch)
	}
}

// fireCallbacks snapshots the callback map under rlock and invokes each
// callback synchronously, so disconnect callbacks always complete before
// the reconnect callbacks of the next connection run. Callbacks must
// therefore be fast and must not block on the WS client's request path.
func (c *WsJsonRpcClient) fireCallbacks(mu *sync.RWMutex, cbs map[string]func()) {
	mu.RLock()
	snapshot := make([]func(), 0, len(cbs))
	for _, cb := range cbs {
		snapshot = append(snapshot, cb)
	}
	mu.RUnlock()
	for _, cb := range snapshot {
		func() {
			defer c.recoverPanic("ws-upstream-callback")
			cb()
		}()
	}
}

// recoverPanic keeps a panic in a callback or a message handler from
// crashing the process. The read loop carries on with the next frame: the
// panic comes from the handler, not the connection, so reconnecting would
// only repeat it.
func (c *WsJsonRpcClient) recoverPanic(scope string) {
	if rec := recover(); rec != nil {
		telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
			scope,
			fmt.Sprintf("project:%s upstream:%s", c.projectId, c.upstream.Id()),
			common.ErrorFingerprint(rec),
		).Inc()
		c.logger.Error().
			Interface("panic", rec).
			Str("stack", string(debug.Stack())).
			Msg("unexpected panic in websocket upstream client")
	}
}

// handleMessage dispatches one frame read from connection epoch.
//
// Envelope routing scans only top-level keys (id, method, params, result) in a
// single zero-allocation pass instead of unmarshalling the whole frame into a
// struct: sonic's arm64 struct decoder (optdec) builds a full DOM tree even for
// json.RawMessage fields, allocating 9-13x on large eth_getLogs frames.
func (c *WsJsonRpcClient) handleMessage(message []byte, epoch uint64) {
	defer c.recoverPanic("ws-upstream-message")
	if !isValidJSONObject(message) {
		c.logger.Warn().Str("raw", string(message)).Msg("failed to parse websocket message")
		return
	}
	env, ok := scanTopLevelJSONObject(message, false)
	if !ok || env.idCount > 1 {
		c.logger.Warn().Str("raw", string(message)).Msg("failed to parse websocket message")
		return
	}

	if env.idCount == 1 {
		idKey, isNull, validID := parseExactWsIDKey(env.idRaw)
		if !validID {
			c.logger.Warn().Str("raw", string(message)).Msg("failed to parse websocket message")
			return
		}
		if !isNull {
			c.pendingMu.Lock()
			p, ok := c.pending[idKey]
			delete(c.pending, idKey)
			abandoned := ok && p.abandoned
			c.pendingMu.Unlock()

			if !ok {
				c.logger.Debug().Str("id", idKey).Msg("received response for unknown request ID")
				return
			}
			if p.maxBytes > 0 && int64(len(message)) > p.maxBytes {
				if p.sub != nil && len(env.resultRaw) > 0 {
					if subID := unquoteJSONString(env.resultRaw); subID != "" {
						go c.UnsubscribeOrphan(strings.Clone(subID), epoch)
					}
				}
				if !abandoned {
					p.ch <- &wsPendingResult{err: common.NewErrEndpointResponseTooLarge(p.maxBytes)}
				}
				return
			}
			if p.sub != nil && len(env.resultRaw) > 0 {
				if subID := unquoteJSONString(env.resultRaw); subID != "" {
					if abandoned {
						go c.UnsubscribeOrphan(strings.Clone(subID), epoch)
						return
					}
					// The id outlives the frame it was decoded from.
					subID = strings.Clone(subID)
					// Register before the next frame is read so no notification
					// is dropped as belonging to an unknown subscription.
					c.subHandlersMu.Lock()
					c.subHandlers[subID] = p.sub.Handler
					c.subHandlersMu.Unlock()
					p.sub.ID, p.sub.Epoch = subID, epoch
				}
			}
			if !abandoned {
				p.ch <- &wsPendingResult{message: message}
			}
			return
		}
	}

	if env.methodCount == 1 {
		method := unquoteJSONString(env.methodRaw)
		if method != "" {
			var params []byte
			if len(env.paramsRaw) > 0 {
				params = append([]byte(nil), env.paramsRaw...)
			}
			c.handleNotification(method, params, epoch)
			return
		}
	}

	c.logger.Debug().Str("raw", string(message)).Msg("received unhandled websocket message")
}

func (c *WsJsonRpcClient) readMessageBounded(conn *websocket.Conn) ([]byte, int64, []byte, error) {
	_, r, err := conn.NextReader()
	if err != nil {
		return nil, 0, nil, err
	}
	limit := c.maxReadBytes.Load()
	msg, prefix, exceeded, err := readBoundedMessage(r, limit)
	if exceeded {
		return nil, limit, prefix, nil
	}
	return msg, 0, nil, err
}

// readBoundedMessage reads a WebSocket message from r directly into a bounded
// buffer, stopping as soon as more than limit bytes are read. When limit is
// exceeded, exceeded is true and prefix holds up to the first 4 KiB of the
// message for envelope attribution.
func readBoundedMessage(r io.Reader, limit int64) (msg []byte, prefix []byte, exceeded bool, err error) {
	if limit <= 0 {
		msg, err = io.ReadAll(r)
		return msg, nil, false, err
	}
	maxAlloc := limit
	if maxAlloc < math.MaxInt64 {
		maxAlloc++
	}
	const maxIntVal = int64(math.MaxInt)
	if maxAlloc > maxIntVal {
		maxAlloc = maxIntVal
	}

	const initCap = 512
	capHint := initCap
	if int64(capHint) > maxAlloc {
		capHint = int(maxAlloc)
	}
	buf := make([]byte, 0, capHint)

	for {
		if len(buf) == cap(buf) {
			if int64(cap(buf)) >= maxAlloc {
				break
			}
			// Probe 1 byte before doubling so a message that ends right at
			// a power-of-two boundary returns EOF without allocating 2x.
			var probe [1]byte
			pn, perr := r.Read(probe[:])
			if pn > 0 {
				if int64(len(buf))+1 > limit {
					const maxPrefix = 4096
					pLen := min(len(buf), maxPrefix)
					prefix = make([]byte, pLen)
					copy(prefix, buf[:pLen])
					return nil, prefix, true, nil
				}
				newCap := cap(buf) * 2
				if int64(newCap) > maxAlloc {
					newCap = int(maxAlloc)
				}
				grown := make([]byte, len(buf), newCap)
				copy(grown, buf)
				buf = append(grown, probe[0])
			}
			if perr == io.EOF {
				return buf, nil, false, nil
			}
			if perr != nil {
				return nil, nil, false, perr
			}
			if pn == 0 {
				continue
			}
		}
		rem := limit - int64(len(buf))
		if rem < 0 {
			break
		}
		avail := buf[len(buf):cap(buf)]
		if rem < int64(len(avail)) {
			avail = avail[:int(rem)+1]
		}
		n, rerr := r.Read(avail)
		if n > 0 {
			buf = buf[:len(buf)+n]
			if int64(len(buf)) > limit {
				const maxPrefix = 4096
				pLen := min(len(buf), maxPrefix)
				prefix = make([]byte, pLen)
				copy(prefix, buf[:pLen])
				return nil, prefix, true, nil
			}
		}
		if rerr == io.EOF {
			return buf, nil, false, nil
		}
		if rerr != nil {
			return nil, nil, false, rerr
		}
	}
	const maxPrefix = 4096
	pLen := min(len(buf), maxPrefix)
	prefix = make([]byte, pLen)
	copy(prefix, buf[:pLen])
	return nil, prefix, true, nil
}

func isValidJSONObject(data []byte) bool {
	if ok, _ := encoder.Valid(data); !ok {
		return false
	}
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

type wsEnvelope struct {
	idRaw       []byte
	idCount     int
	methodRaw   []byte
	methodCount int
	paramsRaw   []byte
	resultRaw   []byte
}

// scanTopLevelJSONObject extracts top-level routing fields from a JSON object in a
// single zero-allocation pass. When allowTruncated is true (prefix of an
// oversized frame), scanning stops at the first incomplete value and returns
// only fields that were completely read before truncation.
func scanTopLevelJSONObject(data []byte, allowTruncated bool) (wsEnvelope, bool) {
	var env wsEnvelope
	i := skipJSONSpace(data, 0)
	if i >= len(data) || data[i] != '{' {
		return env, false
	}
	i++
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return env, allowTruncated
		}
		if data[i] == '}' {
			return env, true
		}
		if data[i] != '"' {
			return env, allowTruncated
		}
		keyStart := i
		keyEnd := skipJSONString(data, i)
		if keyEnd < 0 {
			return env, allowTruncated
		}
		rawKey := data[keyStart:keyEnd]
		i = skipJSONSpace(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return env, allowTruncated
		}
		i = skipJSONSpace(data, i+1)
		if i >= len(data) {
			return env, allowTruncated
		}
		valStart := i
		valEnd := skipJSONValue(data, valStart, allowTruncated)
		if valEnd < 0 {
			return env, allowTruncated
		}
		val := data[valStart:valEnd]
		switch matchWsTopLevelKey(rawKey) {
		case "id":
			env.idCount++
			env.idRaw = val
		case "method":
			env.methodCount++
			env.methodRaw = val
		case "params":
			env.paramsRaw = val
		case "result":
			env.resultRaw = val
		}
		i = skipJSONSpace(data, valEnd)
		if i >= len(data) {
			return env, allowTruncated
		}
		if data[i] == ',' {
			i++
			continue
		}
		if data[i] == '}' {
			return env, true
		}
		return env, allowTruncated
	}
}

func matchWsTopLevelKey(rawKey []byte) string {
	if len(rawKey) < 2 {
		return ""
	}
	inner := rawKey[1 : len(rawKey)-1]
	if bytes.IndexByte(inner, '\\') < 0 {
		switch string(inner) {
		case "id":
			return "id"
		case "method":
			return "method"
		case "params":
			return "params"
		case "result":
			return "result"
		default:
			return ""
		}
	}
	var unescaped string
	if err := common.SonicCfg.Unmarshal(rawKey, &unescaped); err != nil {
		return ""
	}
	return unescaped
}

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func skipJSONString(data []byte, i int) int {
	if i >= len(data) || data[i] != '"' {
		return -1
	}
	i++
	for i < len(data) {
		b := data[i]
		if b == '\\' {
			i += 2
			if i > len(data) {
				return -1
			}
			continue
		}
		if b == '"' {
			return i + 1
		}
		i++
	}
	return -1
}

func skipJSONValue(data []byte, i int, allowTruncated bool) int {
	if i >= len(data) {
		return -1
	}
	switch data[i] {
	case '"':
		return skipJSONString(data, i)
	case '{', '[':
		depth := 1
		i++
		for i < len(data) && depth > 0 {
			switch data[i] {
			case '"':
				i = skipJSONString(data, i)
				if i < 0 {
					return -1
				}
			case '{', '[':
				depth++
				i++
			case '}', ']':
				depth--
				i++
			default:
				i++
			}
		}
		if depth != 0 {
			return -1
		}
		return i
	default:
		start := i
		for i < len(data) {
			switch data[i] {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				if i == start {
					return -1
				}
				return i
			default:
				i++
			}
		}
		// In a truncated prefix, a primitive touching EOF may be cut mid-token.
		if allowTruncated {
			return -1
		}
		if i == start {
			return -1
		}
		return i
	}
}

// parseExactWsIDKey converts a raw JSON "id" token into a pending-map key
// without float64 rounding or precision loss. Fractional numbers (e.g. 1.2)
// and non-scalar tokens are rejected.
func parseExactWsIDKey(rawID []byte) (idKey string, isNull bool, ok bool) {
	trimmed := bytes.TrimSpace(rawID)
	if len(trimmed) == 0 {
		return "", false, false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return "", true, true
	}
	if trimmed[0] == '"' {
		var s string
		if err := common.SonicCfg.Unmarshal(trimmed, &s); err != nil {
			return "", false, false
		}
		return s, false, true
	}
	if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
		s := util.B2Str(trimmed)
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return strconv.FormatUint(u, 10), false, true
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return strconv.FormatInt(n, 10), false, true
		}
		return "", false, false
	}
	return "", false, false
}

func unquoteJSONString(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '"' {
		return ""
	}
	var s string
	if err := common.SonicCfg.Unmarshal(trimmed, &s); err != nil {
		return ""
	}
	return s
}

func (c *WsJsonRpcClient) handleNotification(method string, params []byte, epoch uint64) {
	if method != "eth_subscription" {
		c.logger.Debug().Str("method", method).Msg("received non-subscription notification")
		return
	}

	var notifParams wsNotificationParams
	if err := common.SonicCfg.Unmarshal(params, &notifParams); err != nil {
		c.logger.Warn().Err(err).Msg("failed to parse subscription notification params")
		return
	}

	c.subHandlersMu.RLock()
	handler, ok := c.subHandlers[notifParams.Subscription]
	c.subHandlersMu.RUnlock()

	if !ok {
		c.logger.Debug().Str("subscriptionId", notifParams.Subscription).Msg("received notification for unknown subscription")
		// Nothing owns it: cancel it, unless a subscribe in flight may be
		// about to claim it. Each later notification retries the cancel.
		if notifParams.Subscription != "" && !c.subscribeInFlight() {
			go c.UnsubscribeOrphan(strings.Clone(notifParams.Subscription), epoch)
		}
		return
	}

	handler(params)
}

// subscribeInFlight reports whether an eth_subscribe still has a caller
// waiting for its response.
func (c *WsJsonRpcClient) subscribeInFlight() bool {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for _, p := range c.pending {
		if p.sub != nil && !p.abandoned {
			return true
		}
	}
	return false
}

// writeToConn writes to an explicit connection so callers that need to act
// on a write failure (e.g. pingLoop closing the broken conn) operate on the
// exact connection they wrote to, not whatever c.conn points at by then.
func (c *WsJsonRpcClient) writeToConn(conn *websocket.Conn, messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if err := conn.SetWriteDeadline(time.Now().Add(wsWriteWait)); err != nil {
		return err
	}
	return conn.WriteMessage(messageType, data)
}

// probe pings conn and gives it probeWait to answer: a pong or any frame
// restores the liveness deadline, and a half-open peer sends neither, so
// readLoop tears the connection down and fails its pending requests. A
// probe already armed on conn keeps its deadline.
func (c *WsJsonRpcClient) probe(conn *websocket.Conn) {
	if c.probing.Swap(conn) == conn {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(min(c.probeWait, c.pongWait)))
	if err := c.writeToConn(conn, websocket.PingMessage, nil); err != nil {
		_ = conn.Close()
	}
}

// UnsubscribeOrphan cancels a subscription of connection epoch that nobody
// owns any more. Fire-and-forget: the response is dropped as unknown.
func (c *WsJsonRpcClient) UnsubscribeOrphan(subID string, epoch uint64) {
	body, err := common.SonicCfg.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      c.wireIDCounter.Add(1),
		"method":  "eth_unsubscribe",
		"params":  []string{subID},
	})
	if err != nil {
		return
	}
	c.connMu.Lock()
	conn := c.conn
	live := c.epoch.Load() == epoch
	c.connMu.Unlock()
	if conn != nil && live {
		_ = c.writeToConn(conn, websocket.TextMessage, body)
	}
}

func (c *WsJsonRpcClient) pingLoop() {
	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.setConnectedMetric()
			c.connMu.Lock()
			conn := c.conn
			c.connMu.Unlock()
			if conn == nil {
				continue
			}
			if err := c.writeToConn(conn, websocket.PingMessage, nil); err != nil {
				// Only close it: readLoop's ReadMessage then fails and it
				// tears down and re-dials. Clearing c.conn here instead would
				// leave nobody to re-dial if readLoop was busy in a handler.
				c.logger.Warn().Err(err).Msg("websocket ping write failed, closing connection to force reconnect")
				_ = conn.Close()
			}
		case <-c.appCtx.Done():
			return
		}
	}
}

func (c *WsJsonRpcClient) shutdown() {
	c.connMu.Lock()
	conn := c.conn
	c.connMu.Unlock()

	if conn != nil {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(wsWriteWait),
		)
	}
	c.teardownConn(conn, common.NewErrEndpointRequestCanceled(fmt.Errorf("websocket client shutting down")), nil)
	// readLoop fires no callbacks once the app context is done, so the
	// connection shutdown drops is reported here: its subscriptions died too.
	if conn != nil {
		c.fireCallbacks(&c.onDisconnectMu, c.onDisconnectCbs)
	}
}
