package clients

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic/ast"
	"github.com/bytedance/sonic/encoder"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	"go.opentelemetry.io/otel/trace"
)

type HttpJsonRpcClient interface {
	GetType() ClientType
	SendRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error)
}

type GenericHttpJsonRpcClient struct {
	Url     *url.URL
	headers map[string]string

	proxyPool *ProxyPool

	projectId       string
	upstream        common.Upstream
	appCtx          context.Context
	logger          *zerolog.Logger
	httpClient      *http.Client
	isLogLevelTrace bool

	enableGzip    bool
	supportsBatch bool
	batchMaxSize  int
	batchMaxWait  time.Duration

	batchMu       sync.Mutex
	batchRequests map[interface{}]*batchRequest
	batchDeadline *time.Time
	batchTimer    *time.Timer

	// gzip reader pool to reduce allocations
	gzipPool *util.GzipReaderPool
	// gzip writer pool to reduce allocations when compressing requests
	gzipWriterPool *util.GzipWriterPool

	// Extractor for architecture-specific error normalization
	errorExtractor common.JsonRpcErrorExtractor

	// Maximum time a single Read on an upstream HTTP response body may stall
	// without receiving bytes after headers arrive. Defaults to
	// defaultBodyIdleTimeout; overridden only in tests.
	bodyIdleTimeout time.Duration

	// maxResponseBytes stores the network-level maxResponseBytes cap propagated
	// via Upstream.SetNetworkConfig so internal requests without a bound network
	// (e.g. state pollers sharing an HTTP batch) still enforce the cap.
	maxResponseBytes atomic.Int64
}

// defaultBodyIdleTimeout aborts an upstream HTTP response body when no bytes
// arrive for this long after response headers are received. Unlike
// ResponseHeaderTimeout (which covers TTFB) and http.Client.Timeout (which
// covers the whole request), this timer resets on each read so large,
// steadily streaming responses succeed while stalled bodies fail over fast.
const defaultBodyIdleTimeout = 10 * time.Second

var errBodyReadIdleTimeout = errors.New("upstream response body read stalled")

// idleTimeoutReadCloser wraps an upstream HTTP response body so that if any
// individual Read blocks for longer than timeout without returning bytes, it
// cancels the request context with errBodyReadIdleTimeout. Cancelling the
// request context lets net/http abort the underlying HTTP/1.1 or HTTP/2 stream
// cleanly without racing against an active Read.
type idleTimeoutReadCloser struct {
	rc      io.ReadCloser
	timeout time.Duration
	ctx     context.Context
	cancel  context.CancelCauseFunc
	once    sync.Once
}

func newIdleTimeoutReadCloser(
	rc io.ReadCloser,
	timeout time.Duration,
	ctx context.Context,
	cancel context.CancelCauseFunc,
) io.ReadCloser {
	return &idleTimeoutReadCloser{
		rc:      rc,
		timeout: timeout,
		ctx:     ctx,
		cancel:  cancel,
	}
}

func (r *idleTimeoutReadCloser) Read(p []byte) (int, error) {
	if r.timeout <= 0 {
		return r.rc.Read(p)
	}
	timer := time.AfterFunc(r.timeout, func() {
		r.cancel(errBodyReadIdleTimeout)
	})
	n, err := r.rc.Read(p)
	timer.Stop()
	if err != nil && err != io.EOF && errors.Is(context.Cause(r.ctx), errBodyReadIdleTimeout) {
		return n, errBodyReadIdleTimeout
	}
	return n, err
}

func (r *idleTimeoutReadCloser) Close() error {
	err := r.rc.Close()
	r.once.Do(func() { r.cancel(nil) })
	return err
}

type batchRequest struct {
	ctx      context.Context
	request  *common.NormalizedRequest
	response chan *common.NormalizedResponse
	err      chan error
}

// (gzip pooling implemented via util.GzipReaderPool)

// effectiveCause returns context.Cause(ctx) if set, otherwise ctx.Err(). Use
// whenever the code needs the reason a ctx was canceled or expired, so
// policy-driven sentinels (e.g. common.ErrDynamicTimeoutExceeded) are
// preferred over the generic context.DeadlineExceeded.
func effectiveCause(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func NewGenericHttpJsonRpcClient(
	appCtx context.Context,
	logger *zerolog.Logger,
	projectId string,
	upstream common.Upstream,
	parsedUrl *url.URL,
	jsonRpcCfg *common.JsonRpcUpstreamConfig,
	proxyPool *ProxyPool,
	extractor common.JsonRpcErrorExtractor,
) (HttpJsonRpcClient, error) {
	client := &GenericHttpJsonRpcClient{
		Url:             parsedUrl,
		appCtx:          appCtx,
		logger:          logger,
		projectId:       projectId,
		upstream:        upstream,
		proxyPool:       proxyPool,
		isLogLevelTrace: logger.GetLevel() == zerolog.TraceLevel,
		gzipPool:        util.NewGzipReaderPool(),
		gzipWriterPool:  util.NewGzipWriterPool(),
		errorExtractor:  extractor,
		bodyIdleTimeout: defaultBodyIdleTimeout,
	}

	if util.IsTest() {
		// Tests rely on http.DefaultTransport so HTTP mocking (gock/httpmock,
		// which patch DefaultTransport) can intercept outbound requests.
		client.httpClient = &http.Client{
			Transport: http.DefaultTransport,
		}
	} else {
		// Share ONE *http.Transport (connection pool) per unique upstream across
		// every project. Two projects configuring the identical endpoint reuse the
		// same pool instead of each holding a full idle-connection set + TLS cache.
		// Keying by UniqueUpstreamKey preserves per-upstream isolation within a
		// project and only deduplicates across projects. See transport_pool.go.
		client.httpClient = &http.Client{
			Timeout:   60 * time.Second,
			Transport: sharedTransportPool.GetOrCreate(common.UniqueUpstreamKey(upstream)),
		}
	}

	if jsonRpcCfg != nil {
		if jsonRpcCfg.SupportsBatch != nil && *jsonRpcCfg.SupportsBatch {
			client.supportsBatch = true
			client.batchMaxSize = jsonRpcCfg.BatchMaxSize
			client.batchMaxWait = jsonRpcCfg.BatchMaxWait.Duration()
			client.batchRequests = make(map[interface{}]*batchRequest)
		}

		if jsonRpcCfg.EnableGzip != nil {
			client.enableGzip = *jsonRpcCfg.EnableGzip
		}

		if jsonRpcCfg.Headers != nil {
			client.headers = jsonRpcCfg.Headers
		}

		client.proxyPool = proxyPool
	}

	if capProvider, ok := upstream.(interface{ InitialMaxResponseBytes() int64 }); ok {
		if limit := capProvider.InitialMaxResponseBytes(); limit > 0 {
			client.maxResponseBytes.Store(limit)
		}
	}

	go func() {
		<-appCtx.Done()
		client.shutdown()
	}()

	return client, nil
}

func (c *GenericHttpJsonRpcClient) GetType() ClientType {
	return ClientTypeHttpJsonRpc
}

// SetMaxResponseBytes seeds the fallback per-response byte cap from the
// network configuration so internal requests whose req.Network() is nil
// (such as state pollers sharing an HTTP batch) still observe the cap.
func (c *GenericHttpJsonRpcClient) SetMaxResponseBytes(limit int64) {
	c.maxResponseBytes.Store(limit)
}

func (c *GenericHttpJsonRpcClient) maxResponseBytesFor(req *common.NormalizedRequest) int64 {
	if req != nil {
		if nw := req.Network(); nw != nil {
			return nw.Config().MaxResponseBytesLimit()
		}
	}
	if c != nil {
		return c.maxResponseBytes.Load()
	}
	return 0
}

func (c *GenericHttpJsonRpcClient) SendRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	if !c.supportsBatch {
		return c.sendSingleRequest(ctx, req)
	}

	responseChan := make(chan *common.NormalizedResponse, 1)
	errChan := make(chan error, 1)

	startedAt := time.Now()
	jrReq, err := req.JsonRpcRequest()
	if err != nil {
		return nil, common.NewErrUpstreamRequest(
			err,
			c.upstream,
			req.NetworkId(),
			jrReq.Method,
			0, 0, 0, 0,
		)
	}

	bReq := &batchRequest{
		ctx:      ctx,
		request:  req,
		response: responseChan,
		err:      errChan,
	}

	c.queueRequest(normalizeBatchRequestID(jrReq.ID), bReq)

	select {
	case response := <-responseChan:
		return response, nil
	case err := <-errChan:
		return nil, err
	case <-ctx.Done():
		err := effectiveCause(ctx)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrDynamicTimeoutExceeded) {
			err = common.NewErrEndpointRequestTimeout(time.Since(startedAt), err)
		} else if errors.Is(err, context.Canceled) {
			err = common.NewErrEndpointRequestCanceled(err)
		}
		return nil, err
	case <-c.appCtx.Done():
		return nil, common.NewErrEndpointRequestCanceled(c.appCtx.Err())
	}
}

func (c *GenericHttpJsonRpcClient) shutdown() {
	c.batchMu.Lock()
	if c.batchTimer != nil {
		c.batchTimer.Stop()
	}
	c.processBatch(true)
}

func (c *GenericHttpJsonRpcClient) getHttpClient() *http.Client {
	if c.proxyPool != nil {
		client, err := c.proxyPool.GetClient()
		if c.isLogLevelTrace {
			proxy, _ := client.Transport.(*http.Transport).Proxy(nil)
			c.logger.Trace().Str("proxyPool", c.proxyPool.ID).Str("ptr", fmt.Sprintf("%p", client.Transport)).Str("proxy", proxy.String()).Msgf("using client from proxy pool")
		}
		if err != nil {
			c.logger.Error().Err(err).Msgf("failed to get client from proxy pool")
			return c.httpClient
		}
		return client
	}

	return c.httpClient
}

// dropIdleAfterTimeout closes hc's idle connections once a request on it
// timed out with no response: a black-holed keep-alive pool answers on
// none of its sockets, so the next request opens a new connection rather
// than spend another timeout on the next dead one (spec §19 U4).
func dropIdleAfterTimeout(hc *http.Client, err error) {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrDynamicTimeoutExceeded) {
		hc.CloseIdleConnections()
	}
}

func (c *GenericHttpJsonRpcClient) queueRequest(id interface{}, req *batchRequest) {
	c.logger.Trace().Interface("id", id).Object("request", req.request).Msgf("attempt to queue request for batch")
	c.batchMu.Lock()

	// If the request context is already canceled, fail it immediately and do not queue
	if err := req.ctx.Err(); err != nil {
		c.batchMu.Unlock()
		// Prefer context.Cause so policy-driven sentinels survive.
		if cause := context.Cause(req.ctx); cause != nil {
			err = cause
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrDynamicTimeoutExceeded) {
			req.err <- common.NewErrEndpointRequestTimeout(0, err)
		} else {
			req.err <- common.NewErrEndpointRequestCanceled(err)
		}
		return
	}

	if _, ok := c.batchRequests[id]; ok {
		// We must not include multiple requests with same ID in batch requests
		// to avoid issues when mapping responses.
		c.batchTimer.Stop()
		c.processBatch(true)
		c.queueRequest(id, req)
		return
	}

	c.batchRequests[id] = req
	ctxd, ok := req.ctx.Deadline()
	if ctxd.After(time.Now()) && ok {
		// Use the earliest deadline among queued requests so the batch cancels promptly.
		if c.batchDeadline == nil || ctxd.Before(*c.batchDeadline) {
			duration := time.Until(ctxd)
			c.logger.Trace().Dur("deadline", duration).Msgf("setting batch deadline to earliest request deadline")
			c.batchDeadline = &ctxd
		}
	}

	if c.isLogLevelTrace {
		ids := make([]interface{}, 0, len(c.batchRequests))
		for _, req := range c.batchRequests {
			ids = append(ids, req.request.ID())
			jrr, _ := req.request.JsonRpcRequest()
			jrr.Lock()
			rqs, _ := common.SonicCfg.Marshal(jrr)
			jrr.Unlock()
			c.logger.Trace().Interface("id", req.request.ID()).Str("method", jrr.Method).Msgf("request in batch: %s", string(rqs))
		}
		c.logger.Trace().Interface("ids", ids).Msgf("current batch requests")
	}
	c.logger.Debug().Msgf("queuing request %+v for batch (current batch size: %d)", id, len(c.batchRequests))

	if len(c.batchRequests) == 1 {
		c.logger.Trace().Interface("id", id).Msgf("starting batch timer")
		c.batchTimer = time.AfterFunc(c.batchMaxWait, func() { c.processBatch(false) })
	}

	if len(c.batchRequests) >= c.batchMaxSize {
		c.logger.Trace().Interface("id", id).Msgf("committing batch to process total of %d requests", len(c.batchRequests))
		c.batchTimer.Stop()
		c.processBatch(true)
	} else {
		c.logger.Trace().Interface("id", id).Msgf("continue waiting for batch")
		c.batchMu.Unlock()
	}
}

func (c *GenericHttpJsonRpcClient) processBatch(alreadyLocked bool) {
	if c.appCtx != nil {
		err := c.appCtx.Err()
		if err != nil {
			var msg string
			if err == context.Canceled {
				msg = "shutting down http client batch processing (ignoring batch requests if any)"
				err = nil
			} else {
				msg = "context error on batch processing (ignoring batch requests if any)"
			}
			if c.isLogLevelTrace {
				if !alreadyLocked {
					c.batchMu.Lock()
					alreadyLocked = false
				}
				ids := make([]interface{}, 0, len(c.batchRequests))
				for _, req := range c.batchRequests {
					ids = append(ids, req.request.ID())
				}
				c.batchMu.Unlock()
				c.logger.Trace().Err(err).Interface("remainingIds", ids).Msg(msg)
			} else {
				c.logger.Debug().Err(err).Msg(msg)
			}
			return
		}
	}
	var batchCtx context.Context
	var cancelCtx context.CancelFunc

	if !alreadyLocked {
		c.batchMu.Lock()
	}
	if c.isLogLevelTrace {
		ids := make([]interface{}, 0, len(c.batchRequests))
		for id := range c.batchRequests {
			ids = append(ids, id)
		}
		c.logger.Debug().Interface("ids", ids).Msgf("processing batch with %d requests", len(c.batchRequests))
	} else {
		c.logger.Debug().Msgf("processing batch with %d requests", len(c.batchRequests))
	}
	requests := c.batchRequests
	// Drop any requests that have been canceled before we go out to the network
	for id, br := range requests {
		if err := br.ctx.Err(); err != nil {
			delete(requests, id)
			if cause := context.Cause(br.ctx); cause != nil {
				err = cause
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrDynamicTimeoutExceeded) {
				br.err <- common.NewErrEndpointRequestTimeout(0, err)
			} else {
				br.err <- common.NewErrEndpointRequestCanceled(err)
			}
		}
	}

	if c.batchDeadline != nil {
		duration := time.Until(*c.batchDeadline)
		c.logger.Trace().
			Dur("deadline", duration).
			Msg("creating batch context with earliest deadline")
		batchCtx, cancelCtx = context.WithDeadline(c.appCtx, *c.batchDeadline)
		defer cancelCtx()
	} else {
		batchCtx = c.appCtx
	}
	c.batchRequests = make(map[interface{}]*batchRequest)
	c.batchDeadline = nil
	c.batchMu.Unlock()

	ln := len(requests)
	if ln == 0 {
		return
	}

	batchReq := make([]common.JsonRpcRequest, 0, ln)
	for _, req := range requests {
		jrReq, err := req.request.JsonRpcRequest()
		c.logger.Trace().Interface("id", req.request.ID()).Str("method", jrReq.Method).Msgf("preparing batch request")
		if err != nil {
			req.err <- common.NewErrUpstreamRequest(
				err,
				c.upstream,
				req.request.NetworkId(),
				jrReq.Method,
				0, 0, 0, 0,
			)
			continue
		}
		req.request.RLock()
		jrReq.RLock()
		batchReq = append(batchReq, common.JsonRpcRequest{
			JSONRPC: jrReq.JSONRPC,
			Method:  jrReq.Method,
			Params:  common.WireParams(req.ctx, req.request, jrReq.Params),
			ID:      jrReq.ID,
		})
	}

	requestBody, err := common.SonicCfg.Marshal(batchReq)
	for _, req := range requests {
		req.request.RUnlock()
		jrReq, _ := req.request.JsonRpcRequest()
		if jrReq != nil {
			jrReq.RUnlock()
		}
	}
	if err != nil {
		for _, req := range requests {
			req.err <- err
		}
		return
	}

	reqCtx, cancelReq := context.WithCancelCause(batchCtx)
	defer cancelReq(nil)

	reqStartTime := time.Now()
	httpReq, err := c.prepareRequest(reqCtx, requestBody)
	if err != nil {
		for _, req := range requests {
			req.err <- &common.BaseError{
				Code:    "ErrHttp",
				Message: fmt.Sprintf("%v", err),
				Details: map[string]interface{}{
					"url":        c.Url.String(),
					"upstreamId": c.upstream.Id(),
					"request":    requestBody,
				},
			}
		}
		return
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", fmt.Sprintf("erpc (%s/%s; Project/%s)", common.ErpcVersion, common.ErpcCommitSha, c.projectId))

	c.logger.Debug().Str("host", c.Url.Host).RawJSON("request", requestBody).Interface("headers", httpReq.Header).Msgf("sending json rpc POST request (batch)")

	// pick the client from the proxy pool registry (if configured) or fallback
	hc := c.getHttpClient()
	resp, err := hc.Do(httpReq)
	if err != nil {
		batchCtxErr := batchCtx.Err()
		if batchCause := effectiveCause(batchCtx); batchCause != nil {
			err = batchCause
		}
		dropIdleAfterTimeout(hc, err)
		// Each request's own ctx carries the policy-driven cause (e.g.
		// ErrDynamicTimeoutExceeded), while the shared batch ctx only has the
		// earliest-deadline plain DeadlineExceeded. Prefer the per-request cause
		// so the sentinel survives upstream-level error classification.
		batchTimedOut := errors.Is(err, context.DeadlineExceeded)
		// Only tag bystanders when the shared batchCtx itself expired
		// (batchCtxErr != nil). When batchCtxErr == nil, hc.Timeout / transport
		// timed out and the upstream genuinely failed to answer in time.
		batchDeadlineFired := batchCtxErr != nil && batchTimedOut
		for _, req := range requests {
			reqErr := err
			// Race fix: batchCtx and the per-request failsafe ctx are
			// driven by independent Go runtime timers that both target the
			// same nominal deadline (e.g. upstream-level timeout policy).
			// If batchCtx's timer fires a few microseconds before the
			// failsafe library's timer, context.Cause(req.ctx) is still
			// nil here and the typed sentinel (ErrDynamicTimeoutExceeded)
			// is lost — we'd then emit a generic
			// ErrEndpointRequestTimeout and the upstream-level classifier
			// would NOT promote it to ErrFailsafeTimeoutExceeded. Give
			// req.ctx a brief settle window so its policy-attached cause
			// becomes observable. Once req.ctx.Done() closes, Cause() is
			// stable and reflects the policy sentinel set via
			// context.WithCancelCause / WithTimeoutCause.
			if batchTimedOut {
				select {
				case <-req.ctx.Done():
				case <-time.After(5 * time.Millisecond):
				}
			}
			if rc := context.Cause(req.ctx); rc != nil {
				reqErr = rc
			} else if batchDeadlineFired && req.ctx.Err() == nil {
				// Bystander request: its own deadline did not expire, so the
				// shared batch failed only because another request carried an
				// earlier deadline. Wrap ErrSharedBatchDeadlineExceeded inside
				// ErrEndpointRequestTimeout so network retry still retries it
				// while upstream circuit breakers ignore it.
				reqErr = common.ErrSharedBatchDeadlineExceeded
			}
			if errors.Is(reqErr, context.DeadlineExceeded) ||
				errors.Is(reqErr, common.ErrDynamicTimeoutExceeded) ||
				errors.Is(reqErr, common.ErrSharedBatchDeadlineExceeded) {
				req.err <- common.NewErrEndpointRequestTimeout(time.Since(reqStartTime), reqErr)
			} else if errors.Is(reqErr, context.Canceled) {
				req.err <- common.NewErrEndpointRequestCanceled(reqErr)
			} else {
				req.err <- common.NewErrEndpointTransportFailure(c.Url, reqErr)
			}
		}
		return
	}
	// If batchCtx already canceled by the time we got a response, drop it and signal cancel to callers.
	if cause := context.Cause(batchCtx); cause != nil {
		_ = resp.Body.Close()
		for _, req := range requests {
			req.err <- cause
		}
		return
	}

	c.processBatchResponse(reqCtx, cancelReq, reqStartTime, requests, resp)
}

func (c *GenericHttpJsonRpcClient) processBatchResponse(
	reqCtx context.Context,
	cancelReq context.CancelCauseFunc,
	reqStartTime time.Time,
	requests map[interface{}]*batchRequest,
	resp *http.Response,
) {
	batchMaxBytes := c.batchMaxResponseBytes(requests)
	bodyBytes, cleanup, err := c.readResponseBody(reqCtx, cancelReq, resp, int(resp.ContentLength), batchMaxBytes)
	if err != nil {
		if errors.Is(err, errBodyReadIdleTimeout) || errors.Is(context.Cause(reqCtx), errBodyReadIdleTimeout) {
			err = common.NewErrEndpointRequestTimeout(time.Since(reqStartTime), errBodyReadIdleTimeout)
		} else if common.HasErrorCode(err, common.ErrCodeEndpointResponseTooLarge) {
			if len(requests) == 1 {
				// Re-emit with the single caller's exact configured limit rather
				// than the framing-padded batch read cap.
				for _, req := range requests {
					if reqMax := c.maxResponseBytesFor(req.request); reqMax > 0 {
						err = common.NewErrEndpointResponseTooLarge(reqMax)
					}
				}
			} else {
				// When a multi-request batch crosses the combined read cap before
				// per-item parsing, we cannot attribute the oversized payload to a
				// specific caller. Wrap plain ErrSharedResponseLimitExceeded in a
				// retryable transport failure (never nesting ErrEndpointResponseTooLarge
				// as a StandardError cause) so bystanders retry cleanly without
				// penalizing upstream health or circuit breakers.
				err = common.NewErrEndpointTransportFailure(c.Url, common.ErrSharedResponseLimitExceeded)
			}
		}
		for _, req := range requests {
			req.err <- err
		}
		return
	}
	if cleanup != nil {
		defer cleanup()
	}

	bodyStr := util.B2Str(bodyBytes)
	searcher := ast.NewSearcher(bodyStr)
	searcher.CopyReturn = false
	searcher.ConcurrentRead = false
	searcher.ValidateJSON = false

	if c.isLogLevelTrace {
		if len(bodyBytes) > 20*1024 {
			c.logger.Trace().Str("head", string(bodyBytes[:20*1024])).Str("tail", string(bodyBytes[len(bodyBytes)-20*1024:])).Msgf("processing batch response from upstream (trimmed to first and last 20k)")
		} else {
			c.logger.Trace().RawJSON("response", bodyBytes).Msgf("processing batch response from upstream")
		}
	}

	var rootNode ast.Node
	if valid, _ := encoder.Valid(bodyBytes); !valid {
		err = common.NewErrUpstreamMalformedResponse(fmt.Errorf("malformed JSON batch response"), c.upstream)
	} else {
		rootNode, err = searcher.GetByPath()
	}
	if err != nil {
		jrResp := &common.JsonRpcResponse{}
		defer jrResp.Free()
		// Copy bodyBytes on this cold error path: defer cleanup() returns the
		// underlying buffer to util.bufPool on return, and ParseError retains
		// slices of its input string inside jrResp.Error.
		err = jrResp.ParseError(string(bodyBytes))
		if err != nil {
			for _, req := range requests {
				req.err <- err
			}
			return
		}
		for _, req := range requests {
			jrr, err := jrResp.Clone()
			if err != nil {
				req.err <- err
			} else {
				nr := common.NewNormalizedResponse().
					WithRequest(req.request).
					WithJsonRpcResponse(jrr)
				// We only need nr to normalize the error; ensure it does not leak.
				err = c.normalizeJsonRpcError(resp, nr)
				nr.Release()
				req.err <- err
			}
		}
		return
	}

	if rootNode.TypeSafe() == ast.V_ARRAY {
		arrNodes, err := rootNode.ArrayUseNode()
		if err != nil {
			for _, req := range requests {
				req.err <- err
			}
			return
		}
		for _, elemNode := range arrNodes {
			rawElem, _ := elemNode.Raw()
			env, envOk := scanTopLevelJSONObject(util.S2Bytes(rawElem), false)
			if !envOk || env.idCount != 1 {
				c.logger.Warn().Msgf("unexpected response received without unambiguous ID: %s", bodyStr)
				continue
			}
			id := parseRawBatchID(util.B2Str(env.idRaw))
			if id == nil {
				c.logger.Warn().Msgf("unexpected response received without ID: %s", bodyStr)
				continue
			}
			req, ok := requests[id]
			if !ok {
				c.logger.Warn().Msgf("unexpected response received with ID: %v", id)
				continue
			}
			if reqMax := c.maxResponseBytesFor(req.request); reqMax > 0 && int64(len(rawElem)) > reqMax {
				req.err <- common.NewErrEndpointResponseTooLarge(reqMax)
				delete(requests, id)
				continue
			}
			jrResp, err := getJsonRpcResponseFromNode(elemNode)
			nr := common.NewNormalizedResponse().WithRequest(req.request).WithJsonRpcResponse(jrResp)
			if err != nil {
				// Defensive: although err is from getJsonRpcResponseFromNode, release nr just in case
				nr.Release()
				req.err <- err
			} else {
				// If this specific request's context is already canceled, don't deliver the response.
				if cause := context.Cause(req.ctx); cause != nil {
					nr.Release()
					req.err <- cause
				} else {
					err := c.normalizeJsonRpcError(resp, nr)
					if err != nil {
						nr.Release()
						req.err <- err
					} else {
						req.response <- nr
					}
				}
			}
			delete(requests, id)
		}
		// Handle any remaining requests that didn't receive a response
		anyMissingId := false
		for _, req := range requests {
			req.err <- fmt.Errorf("no response received for request ID: %d", req.request.ID())
			anyMissingId = true
		}
		if anyMissingId {
			c.logger.Error().Str("response", string(bodyBytes)).Msgf("some requests did not receive a response (matching ID)")
		}
	} else if rootNode.TypeSafe() == ast.V_OBJECT {
		// Single object response:
		// 1. Reject duplicate top-level "id" keys up front.
		// 2. For batch-wide error objects (JSON-RPC error or HTTP >= 400, whether
		//    id is absent, null, or echoes one request's id), fan out independent
		//    clones to every caller (preserving shared-limit retryability if an
		//    oversized batch error exceeds a caller's cap on a multi-item batch).
		// 3. For success objects, route only to the matching ID (or the sole
		//    caller on a 1-item batch when id is absent/null) with per-item cap
		//    enforcement, and never share one caller's result with another.
		env, envOk := scanTopLevelJSONObject(bodyBytes, false)
		if !envOk || env.idCount > 1 {
			malformed := common.NewErrUpstreamMalformedResponse(fmt.Errorf("ambiguous or malformed single-object batch response"), c.upstream)
			for _, req := range requests {
				req.err <- malformed
			}
			return
		}
		_, rawResultErr := rootNode.GetByPath("result").Raw()
		rawError, rawErrorErr := rootNode.GetByPath("error").Raw()
		trimmedErr := strings.TrimSpace(rawError)
		hasError := (rawErrorErr == nil && trimmedErr != "" && trimmedErr != "null") ||
			(rawResultErr != nil && rawErrorErr != nil)
		isNullOrAbsentID := env.idCount == 0 || bytes.Equal(bytes.TrimSpace(env.idRaw), []byte("null"))
		// Only unaddressed objects (absent/null id) with an error or HTTP >= 400
		// qualify as batch-wide errors. Any addressed payload (non-null id) stays
		// isolated to its matching caller regardless of HTTP status so one
		// caller's terminal error (e.g. HTTP 400 execution reverted) can never
		// terminate an unrelated caller in the same batch.
		isBatchError := isNullOrAbsentID && (hasError || resp.StatusCode >= http.StatusBadRequest)

		if !isBatchError {
			var targetID interface{}
			var targetReq *batchRequest
			if !isNullOrAbsentID {
				if id := parseRawBatchID(util.B2Str(env.idRaw)); id != nil {
					if req, ok := requests[id]; ok {
						targetID, targetReq = id, req
					}
				}
			} else if len(requests) == 1 {
				for k, req := range requests {
					targetID, targetReq = k, req
				}
			}

			if targetReq != nil {
				if reqMax := c.maxResponseBytesFor(targetReq.request); reqMax > 0 && int64(len(bodyBytes)) > reqMax {
					targetReq.err <- common.NewErrEndpointResponseTooLarge(reqMax)
				} else {
					jrResp, err := getJsonRpcResponseFromNode(rootNode)
					if err != nil {
						targetReq.err <- err
					} else {
						nr := common.NewNormalizedResponse().WithRequest(targetReq.request).WithJsonRpcResponse(jrResp)
						if cause := context.Cause(targetReq.ctx); cause != nil {
							nr.Release()
							targetReq.err <- cause
						} else if err := c.normalizeJsonRpcError(resp, nr); err != nil {
							nr.Release()
							targetReq.err <- err
						} else {
							targetReq.response <- nr
						}
					}
				}
				delete(requests, targetID)
				for _, other := range requests {
					// Derive any bystander error from HTTP status alone (never
					// forwarding the addressed caller's error message or data).
					if resp.StatusCode == http.StatusTooManyRequests {
						other.err <- common.NewErrEndpointCapacityExceeded(fmt.Errorf("upstream returned HTTP 429 for batch"))
					} else {
						other.err <- fmt.Errorf("no response received for request ID: %v", other.request.ID())
					}
				}
				return
			}

			if resp.StatusCode == http.StatusTooManyRequests {
				capErr := common.NewErrEndpointCapacityExceeded(fmt.Errorf("upstream returned HTTP 429 for batch"))
				for _, req := range requests {
					req.err <- capErr
				}
				return
			}
			malformed := common.NewErrUpstreamMalformedResponse(fmt.Errorf("unexpected single-object response without matching request ID"), c.upstream)
			for _, req := range requests {
				req.err <- malformed
			}
			return
		}

		// Reject before decoding error bytes if every caller's cap is exceeded.
		anyWithinCap := false
		for _, req := range requests {
			reqMax := c.maxResponseBytesFor(req.request)
			if reqMax <= 0 || int64(len(bodyBytes)) <= reqMax {
				anyWithinCap = true
				break
			}
		}
		if !anyWithinCap {
			for _, req := range requests {
				if cause := context.Cause(req.ctx); cause != nil {
					req.err <- cause
					continue
				}
				reqMax := c.maxResponseBytesFor(req.request)
				if len(requests) == 1 {
					req.err <- common.NewErrEndpointResponseTooLarge(reqMax)
				} else {
					req.err <- common.NewErrEndpointTransportFailure(c.Url, common.ErrSharedResponseLimitExceeded)
				}
			}
			return
		}

		jrResp, err := getJsonRpcResponseFromNode(rootNode)
		if err != nil {
			for _, req := range requests {
				req.err <- err
			}
			return
		}
		defer jrResp.Free()
		for _, req := range requests {
			if cause := context.Cause(req.ctx); cause != nil {
				req.err <- cause
				continue
			}
			if reqMax := c.maxResponseBytesFor(req.request); reqMax > 0 && int64(len(bodyBytes)) > reqMax {
				if len(requests) == 1 {
					req.err <- common.NewErrEndpointResponseTooLarge(reqMax)
				} else {
					req.err <- common.NewErrEndpointTransportFailure(c.Url, common.ErrSharedResponseLimitExceeded)
				}
				continue
			}
			cloned, cerr := jrResp.Clone()
			if cerr != nil {
				req.err <- cerr
				continue
			}
			nr := common.NewNormalizedResponse().WithRequest(req.request).WithJsonRpcResponse(cloned)
			if err := c.normalizeJsonRpcError(resp, nr); err != nil {
				nr.Release()
				req.err <- err
			} else if len(requests) == 1 {
				req.response <- nr
			} else {
				nr.Release()
				req.err <- common.NewErrUpstreamMalformedResponse(fmt.Errorf("unexpected single-object response for multi-request batch (status %d)", resp.StatusCode), c.upstream)
			}
		}
	} else {
		// Unexpected response type
		for _, req := range requests {
			req.err <- common.NewErrUpstreamMalformedResponse(fmt.Errorf("unexpected response type (not array nor object): %s", bodyStr), c.upstream)
		}
	}
}

func getJsonRpcResponseFromNode(rootNode ast.Node) (*common.JsonRpcResponse, error) {
	idNode := rootNode.GetByPath("id")
	rawID, _ := idNode.Raw()
	resultNode := rootNode.GetByPath("result")
	rawResult, rawResultErr := resultNode.Raw()
	errorNode := rootNode.GetByPath("error")
	rawError, rawErrorErr := errorNode.Raw()

	if rawResultErr != nil && rawErrorErr != nil {
		jrResp := &common.JsonRpcResponse{}

		if rawID != "" {
			err := jrResp.SetIDBytes([]byte(rawID))
			if err != nil {
				return nil, err
			}
		}

		cause := fmt.Sprintf("cannot parse json rpc response from upstream, for result: %s, for error: %s", rawResult, rawError)
		jrResp.Error = common.NewErrJsonRpcExceptionExternal(
			int(common.JsonRpcErrorParseException),
			cause,
			"",
		)

		return jrResp, nil
	}

	return common.NewJsonRpcResponseFromBytes(
		[]byte(rawID),
		[]byte(rawResult),
		[]byte(rawError),
	)
}

func (c *GenericHttpJsonRpcClient) sendSingleRequest(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	ctx, span := common.StartSpan(ctx, "HttpJsonRpcClient.sendSingleRequest",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("network.id", req.NetworkId()),
			attribute.String("upstream.id", c.upstream.Id()),
			semconv.PeerServiceKey.String(c.Url.Hostname()),
		),
	)
	defer span.End()

	if common.IsTracingDetailed() {
		span.SetAttributes(
			attribute.String("request.id", fmt.Sprintf("%v", req.ID())),
		)
	}

	// TODO check if context is cancellable and then get the "cause" that is already set
	jrReq, err := req.JsonRpcRequest()
	if err != nil || jrReq == nil {
		method, _ := req.Method()
		common.SetTraceSpanError(span, err)
		return nil, common.NewErrUpstreamRequest(
			err,
			c.upstream,
			req.NetworkId(),
			method,
			0,
			0,
			0,
			0,
		)
	}

	jrReq.RLock()
	span.SetAttributes(attribute.String("request.method", jrReq.Method))
	requestBody, err := common.SonicCfg.Marshal(common.JsonRpcRequest{
		JSONRPC: jrReq.JSONRPC,
		Method:  jrReq.Method,
		Params:  common.WireParams(ctx, req, jrReq.Params),
		ID:      jrReq.ID,
	})
	jrReq.RUnlock()
	if err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	reqCtx, cancelReq := context.WithCancelCause(ctx)
	reqStartTime := time.Now()
	httpReq, err := c.prepareRequest(reqCtx, requestBody)
	if err != nil {
		cancelReq(nil)
		common.SetTraceSpanError(span, err)
		return nil, &common.BaseError{
			Code:    "ErrHttp",
			Message: fmt.Sprintf("%v", err),
			Details: map[string]interface{}{
				"url":        c.Url.String(),
				"upstreamId": c.upstream.Id(),
				"request":    requestBody,
			},
		}
	}

	// Add headers to forward
	for key, values := range req.ForwardHeaders {
		for _, value := range values {
			httpReq.Header.Add(key, value)
		}
	}

	c.logger.Debug().Str("host", c.Url.Host).RawJSON("request", requestBody).Interface("headers", httpReq.Header).Msg("sending json rpc POST request (single)")

	hc := c.getHttpClient()
	resp, err := hc.Do(httpReq)
	if err != nil {
		cancelReq(nil)
		cause := effectiveCause(ctx)
		c.logger.Debug().Err(err).Object("request", req).AnErr("contextError", cause).Msg("transport failure while sending single request")
		if cause != nil {
			err = cause
		}
		dropIdleAfterTimeout(hc, err)
		common.SetTraceSpanError(span, err)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, common.ErrDynamicTimeoutExceeded) {
			return nil, common.NewErrEndpointRequestTimeout(time.Since(reqStartTime), err)
		} else if errors.Is(err, context.Canceled) {
			return nil, common.NewErrEndpointRequestCanceled(err)
		}
		return nil, common.NewErrEndpointTransportFailure(c.Url, err)
	}
	// DO NOT close resp.Body here - it will be closed by NormalizedResponse after reading

	var bodyReader io.ReadCloser = newIdleTimeoutReadCloser(resp.Body, c.bodyIdleTimeout, reqCtx, cancelReq)
	maxBytes := c.maxResponseBytesFor(req)
	if maxBytes > 0 && resp.Header.Get("Content-Encoding") == "" && resp.ContentLength > maxBytes {
		_ = bodyReader.Close()
		tooLargeErr := common.NewErrEndpointResponseTooLarge(maxBytes)
		common.SetTraceSpanError(span, tooLargeErr)
		return nil, tooLargeErr
	}
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gzReader, err := c.gzipPool.GetReset(bodyReader)
		if err != nil {
			_ = bodyReader.Close() // Closes resp.Body and cancels reqCtx
			if errors.Is(context.Cause(reqCtx), errBodyReadIdleTimeout) {
				err = common.NewErrEndpointRequestTimeout(time.Since(reqStartTime), errBodyReadIdleTimeout)
				common.SetTraceSpanError(span, err)
				return nil, err
			}
			return nil, common.NewErrEndpointTransportFailure(c.Url, fmt.Errorf("cannot create gzip reader: %w", err))
		}
		// The wrapper closes bodyReader too (closing resp.Body and cancelling reqCtx); gzip.Reader.Close does not.
		bodyReader = c.gzipPool.WrapGzipReader(gzReader, bodyReader)
	}
	var limiter *limitedResponseReadCloser
	if maxBytes > 0 {
		limiter = &limitedResponseReadCloser{rc: bodyReader, maxBytes: maxBytes}
		bodyReader = limiter
	}

	expectedSize := int(resp.ContentLength)
	if maxBytes > 0 && int64(expectedSize) > maxBytes {
		expectedSize = int(maxBytes)
	}

	nr := common.NewNormalizedResponse().
		WithRequest(req).
		WithBody(bodyReader).
		WithExpectedSize(expectedSize)

	err = c.normalizeJsonRpcError(resp, nr)
	if limiter != nil && limiter.exceeded {
		nr.Release()
		tooLargeErr := common.NewErrEndpointResponseTooLarge(maxBytes)
		common.SetTraceSpanError(span, tooLargeErr)
		return nil, tooLargeErr
	}
	if errors.Is(context.Cause(reqCtx), errBodyReadIdleTimeout) {
		nr.Release()
		timeoutErr := common.NewErrEndpointRequestTimeout(time.Since(reqStartTime), errBodyReadIdleTimeout)
		common.SetTraceSpanError(span, timeoutErr)
		return nil, timeoutErr
	}
	if err != nil {
		common.SetTraceSpanError(span, err)
	}

	return nr, err
}

func (c *GenericHttpJsonRpcClient) prepareRequest(ctx context.Context, body []byte) (*http.Request, error) {
	var bodyReader io.Reader = bytes.NewReader(body)
	var pooledRC io.ReadCloser
	contentLength := int64(len(body))

	// Check if gzip compression is enabled
	if c.enableGzip {
		buf := util.BorrowBuf()
		gw := c.gzipWriterPool.Get(buf)
		if _, err := gw.Write(body); err != nil {
			c.gzipWriterPool.Put(gw)
			util.ReturnBuf(buf)
			return nil, err
		}
		if err := gw.Close(); err != nil {
			c.gzipWriterPool.Put(gw)
			util.ReturnBuf(buf)
			return nil, err
		}
		c.gzipWriterPool.Put(gw)
		if c.isLogLevelTrace {
			compressedSize := buf.Len()
			originalSize := len(body)
			c.logger.Trace().
				Int("originalSize", originalSize).
				Int("compressedSize", compressedSize).
				Float64("compressionRatio", float64(compressedSize)/float64(originalSize)).
				Msg("compressed request body")
		}
		// Wrap pooled buffer so it is returned when the request body is consumed
		prc := util.NewPooledBufferReadCloser(buf)
		pooledRC = prc
		bodyReader = prc
		contentLength = int64(buf.Len())
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.Url.String(), bodyReader)
	if err != nil {
		if pooledRC != nil {
			_ = pooledRC.Close()
		}
		return nil, err
	}
	// NewRequest infers the length only for *bytes.Reader and friends; without
	// it the pooled gzip body goes out chunked, which costs more on the wire
	// than gzip saves on small requests.
	httpReq.ContentLength = contentLength

	httpReq.Header.Set("Accept-Encoding", "gzip")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", fmt.Sprintf("erpc (%s/%s; Project/%s)", common.ErpcVersion, common.ErpcCommitSha, c.projectId))

	// Add gzip header if compression is enabled
	if c.enableGzip {
		httpReq.Header.Set("Content-Encoding", "gzip")
	}

	// Add custom headers if provided
	for k, v := range c.headers {
		httpReq.Header.Set(k, v)
	}

	// Inject OpenTelemetry trace context into HTTP headers
	propagator := propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
	propagator.Inject(ctx, propagation.HeaderCarrier(httpReq.Header))

	return httpReq, nil
}

func (c *GenericHttpJsonRpcClient) readResponseBody(
	reqCtx context.Context,
	cancelReq context.CancelCauseFunc,
	resp *http.Response,
	expectedSize int,
	maxBytes int64,
) ([]byte, func(), error) {
	bodyReader := newIdleTimeoutReadCloser(resp.Body, c.bodyIdleTimeout, reqCtx, cancelReq)
	var reader io.ReadCloser = bodyReader
	defer bodyReader.Close()

	if maxBytes > 0 && resp.Header.Get("Content-Encoding") == "" && resp.ContentLength > maxBytes {
		return nil, nil, common.NewErrEndpointResponseTooLarge(maxBytes)
	}

	// Check if response is gzipped
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gr, err := c.gzipPool.GetReset(bodyReader)
		if err != nil {
			if errors.Is(context.Cause(reqCtx), errBodyReadIdleTimeout) {
				return nil, nil, errBodyReadIdleTimeout
			}
			return nil, nil, fmt.Errorf("error creating gzip reader: %w", err)
		}
		defer c.gzipPool.Put(gr)
		reader = gr
	}

	if maxBytes > 0 {
		reader = &limitedResponseReadCloser{rc: reader, maxBytes: maxBytes}
		if int64(expectedSize) > maxBytes {
			expectedSize = int(maxBytes)
		}
	}

	return util.ReadAll(reader, expectedSize)
}

// normalizeBatchRequestID canonicalizes numeric request IDs to int64 so
// map lookups match parseRawBatchID without float64 precision loss.
func normalizeBatchRequestID(id interface{}) interface{} {
	switch v := id.(type) {
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint:
		if uint64(v) <= math.MaxInt64 {
			return int64(v)
		}
		return uint64(v)
	case uint32:
		return int64(v)
	case uint64:
		if v <= math.MaxInt64 {
			return int64(v)
		}
		return v
	case float64:
		if math.Trunc(v) == v && v >= math.MinInt64 && v <= float64(1<<53) {
			return int64(v)
		}
		return v
	default:
		return id
	}
}

// parseRawBatchID parses a JSON-RPC response "id" token without losing 64-bit
// integer precision through float64.
func parseRawBatchID(rawID string) interface{} {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
		if idInt, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return idInt
		}
		if idUint, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
			return idUint
		}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := common.SonicCfg.UnmarshalFromString(trimmed, &s); err == nil {
			return s
		}
		return nil
	}
	return nil
}

// batchMaxResponseBytes returns the combined decompressed byte cap for a batch
// response when every request in the batch carries a cap (plus a small JSON
// array framing and whitespace allowance so N exact-cap items with spaces or a
// trailing newline still fit), or 0 if any request is uncapped.
func (c *GenericHttpJsonRpcClient) batchMaxResponseBytes(requests map[interface{}]*batchRequest) int64 {
	if len(requests) == 0 {
		return 0
	}
	var total int64
	for _, br := range requests {
		capBytes := c.maxResponseBytesFor(br.request)
		if capBytes <= 0 {
			return 0
		}
		if capBytes > math.MaxInt64-total {
			return math.MaxInt64
		}
		total += capBytes
	}
	framing := int64(len(requests))*4 + 16
	if framing > math.MaxInt64-total {
		return math.MaxInt64
	}
	return total + framing
}

// limitedResponseReadCloser aborts reading once more than maxBytes have been
// consumed (counted after gzip decompression) so an oversized upstream body
// cannot exhaust memory.
type limitedResponseReadCloser struct {
	rc       io.ReadCloser
	maxBytes int64
	read     int64
	exceeded bool
}

func (l *limitedResponseReadCloser) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, common.NewErrEndpointResponseTooLarge(l.maxBytes)
	}
	rem := l.maxBytes - l.read
	if rem < 0 {
		l.exceeded = true
		return 0, common.NewErrEndpointResponseTooLarge(l.maxBytes)
	}
	if rem < math.MaxInt64 && int64(len(p)) > rem+1 {
		p = p[:rem+1]
	}
	n, err := l.rc.Read(p)
	l.read += int64(n)
	if l.read > l.maxBytes {
		l.exceeded = true
		return n, common.NewErrEndpointResponseTooLarge(l.maxBytes)
	}
	return n, err
}

func (l *limitedResponseReadCloser) Close() error {
	return l.rc.Close()
}

func (c *GenericHttpJsonRpcClient) normalizeJsonRpcError(r *http.Response, nr *common.NormalizedResponse) error {
	jr, err := nr.JsonRpcResponse()

	if c.isLogLevelTrace {
		if jr != nil {
			maxTraceSize := 20 * 1024
			result := jr.GetResultBytes()
			if len(result) > maxTraceSize {
				tailStart := len(result) - maxTraceSize
				if tailStart < maxTraceSize {
					tailStart = maxTraceSize
				}
				c.logger.Trace().Int("statusCode", r.StatusCode).Str("head", string(result[:maxTraceSize])).Str("tail", string(result[tailStart:])).Msgf("processing json rpc response from upstream (trimmed to first and last 20k)")
			} else {
				if len(result) > 0 {
					if common.IsSemiValidJson(result) {
						c.logger.Trace().Int("statusCode", r.StatusCode).RawJSON("result", result).Interface("error", jr.Error).Msgf("processing json rpc response from upstream")
					} else {
						c.logger.Trace().Int("statusCode", r.StatusCode).Str("result", string(result)).Interface("error", jr.Error).Msgf("processing malformed json-rpc result response from upstream")
					}
				} else {
					c.logger.Trace().Int("statusCode", r.StatusCode).Interface("error", jr.Error).Msgf("processing empty json-rpc result response from upstream")
				}
			}
		}
	}

	return classifyJsonRpcError(r, nr, jr, err, c.errorExtractor, c.upstream)
}

// classifyJsonRpcError turns a parsed upstream response into a normalized
// error (nil on success). Shared by the HTTP and WebSocket clients; WS
// callers pass a synthetic 200 response since the frame has no HTTP status.
func classifyJsonRpcError(r *http.Response, nr *common.NormalizedResponse, jr *common.JsonRpcResponse, err error, extractor common.JsonRpcErrorExtractor, ups common.Upstream) error {
	if err != nil {
		e := common.NewErrJsonRpcExceptionInternal(
			0,
			common.JsonRpcErrorParseException,
			"could not parse json rpc response from upstream",
			err,
			map[string]interface{}{
				"upstreamId": ups.Id(),
				"statusCode": r.StatusCode,
				"headers":    r.Header,
			},
		)
		return e
	}

	// A context cancellation during response body parsing (or any other
	// phase) can surface as a JSON-RPC error whose message contains the
	// Go context sentinel strings. Reclassify before the error extractor
	// turns it into a generic ServerSideException — the upstream didn't
	// actually fail.
	if jr != nil && jr.Error != nil {
		msg := jr.Error.Message
		if strings.Contains(msg, "context canceled") {
			return common.NewErrEndpointRequestCanceled(
				fmt.Errorf("response processing interrupted: %s", msg),
			)
		}
		if strings.Contains(msg, "context deadline exceeded") {
			return common.NewErrEndpointRequestTimeout(0,
				fmt.Errorf("response processing timed out: %s", msg),
			)
		}
	}

	if extractor != nil {
		if e := extractor.Extract(r, nr, jr, ups); e != nil {
			return e
		}
	}

	if jr == nil || jr.Error == nil {
		return nil
	}

	e := common.NewErrJsonRpcExceptionInternal(
		0,
		common.JsonRpcErrorServerSideException,
		"unknown json-rpc error",
		jr.Error,
		map[string]interface{}{
			"upstreamId": ups.Id(),
			"statusCode": r.StatusCode,
			"headers":    r.Header,
		},
	)

	return e
}
