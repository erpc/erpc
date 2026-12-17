package common

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

type NormalizedResponse struct {
	sync.RWMutex

	request      *NormalizedRequest
	body         io.ReadCloser
	expectedSize int

	fromCache atomic.Bool
	// cacheable is the write-admission mark set by modules (consensus in v1).
	// nil = undecided; true/false = explicit. Cache.Set combines this with
	// cachingStrategy (see AllowsCacheWrite).
	cacheable atomic.Pointer[bool]
	attempts  atomic.Value
	retries   atomic.Value
	hedges    atomic.Value
	upstream  atomic.Value
	// source names the part of eRPC that built a response no upstream gave:
	// one of the Source* labels.
	source atomic.Pointer[string]

	jsonRpcResponse atomic.Pointer[JsonRpcResponse]
	evmBlockNumber  atomic.Value
	evmBlockRef     atomic.Value
	finality        atomic.Value // Cached finality state

	// integrityRejected marks a response a content-integrity check rejected: it
	// must never (re-)enter a request's last-valid-response slot (an attempt
	// stores its response as LVR BEFORE post-forward validation runs, so a
	// hedged corrupt body could otherwise be re-served after the reject).
	integrityRejected atomic.Bool

	// parseOnce ensures JsonRpcResponse is parsed only once
	parseOnce sync.Once

	duration time.Duration
	// sentAt is when the request this answers was sent to its upstream.
	sentAt time.Time
	// tryDuration is how long the upstream try that produced this answer
	// took, valid when tried is set.
	tryDuration time.Duration
	tried       bool

	// pendingOps tracks background users (e.g., async cache writes).
	// Release will wait for all pending ops to finish before freeing buffers.
	pendingOps sync.WaitGroup

	// bodyOnce ensures the response body is closed exactly once
	bodyOnce sync.Once
	// bodyMu coordinates concurrent parsing and releasing of the body
	bodyMu sync.RWMutex

	// releaseOnce ensures Release() is idempotent — safe to call multiple times
	releaseOnce sync.Once
}

var _ ResponseMetadata = &NormalizedResponse{}

type ResponseMetadata interface {
	FromCache() bool
	Attempts() int
	Retries() int
	Hedges() int
	UpstreamId() string
	IsObjectNull(ctx ...context.Context) bool
}

func LookupResponseMetadata(err error) ResponseMetadata {
	if err == nil {
		return nil
	}

	if uer, ok := err.(ResponseMetadata); ok {
		return uer
	}

	if ser, ok := err.(StandardError); ok {
		if cs := ser.GetCause(); cs != nil {
			return LookupResponseMetadata(cs)
		}
	}

	return nil
}

func NewNormalizedResponse() *NormalizedResponse {
	return &NormalizedResponse{}
}

func (r *NormalizedResponse) LockWithTrace(ctx context.Context) {
	_, span := StartDetailSpan(ctx, "Response.Lock")
	defer span.End()
	r.Lock()
}

func (r *NormalizedResponse) RLockWithTrace(ctx context.Context) {
	_, span := StartDetailSpan(ctx, "Response.RLock")
	defer span.End()
	r.RLock()
}

func (r *NormalizedResponse) FromCache() bool {
	if r == nil {
		return false
	}
	return r.fromCache.Load()
}

func (r *NormalizedResponse) SetFromCache(fromCache bool) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.fromCache.Store(fromCache)
	return r
}

// Cacheable returns the write-admission mark (nil = undecided).
func (r *NormalizedResponse) Cacheable() *bool {
	if r == nil {
		return nil
	}
	return r.cacheable.Load()
}

// SetCacheable stores the write-admission mark. Pass nil to clear (undecided).
func (r *NormalizedResponse) SetCacheable(v *bool) *NormalizedResponse {
	if r == nil {
		return r
	}
	if v == nil {
		r.cacheable.Store(nil)
		return r
	}
	b := *v
	r.cacheable.Store(&b)
	return r
}

func (r *NormalizedResponse) EvmBlockRef() interface{} {
	if r == nil {
		return nil
	}
	return r.evmBlockRef.Load()
}

func (r *NormalizedResponse) SetEvmBlockRef(blockRef interface{}) {
	if r == nil || blockRef == nil {
		return
	}
	r.evmBlockRef.Store(blockRef)
}

func (r *NormalizedResponse) EvmBlockNumber() interface{} {
	if r == nil {
		return nil
	}
	return r.evmBlockNumber.Load()
}

func (r *NormalizedResponse) SetEvmBlockNumber(blockNumber interface{}) {
	if r == nil || blockNumber == nil {
		return
	}
	r.evmBlockNumber.Store(blockNumber)
}

func (r *NormalizedResponse) Finality(ctx context.Context) DataFinalityState {
	if r == nil {
		return DataFinalityStateUnknown
	}

	// Check if we have a cached value
	if f := r.finality.Load(); f != nil {
		return f.(DataFinalityState)
	}

	// Prefer request's finality if it's already known as realtime.
	// This preserves metrics semantics when original requests used block tags like "latest"/"finalized"
	// that may have been translated to concrete numbers later in the pipeline.
	if r.request != nil {
		if rf := r.request.Finality(ctx); rf == DataFinalityStateRealtime {
			r.finality.Store(rf)
			return rf
		}
	}

	// Calculate and cache the finality
	if r.request != nil && r.request.network != nil {
		finality := r.request.network.GetFinality(ctx, r.request, r)
		// Only cache if we got a definitive answer (not unknown)
		if finality != DataFinalityStateUnknown {
			r.finality.Store(finality)
		}
		return finality
	}

	return DataFinalityStateUnknown
}

func (r *NormalizedResponse) Duration() time.Duration {
	if r == nil {
		return 0
	}
	return r.duration
}

// SentAt is when the request this answers was sent to its upstream; zero
// for an answer no upstream sent now.
func (r *NormalizedResponse) SentAt() time.Time {
	if r == nil {
		return time.Time{}
	}
	return r.sentAt
}

func (r *NormalizedResponse) SetSentAt(at time.Time) {
	if r == nil {
		return
	}
	r.sentAt = at
}

// TryDuration is how long the upstream try that produced this answer took;
// false for an answer no upstream try produced now (a cache hit, a local
// answer, a multiplexed copy).
func (r *NormalizedResponse) TryDuration() (time.Duration, bool) {
	if r == nil {
		return 0, false
	}
	return r.tryDuration, r.tried
}

// SetTryDuration records how long the upstream try that produced this answer
// took, from its send to its answer.
func (r *NormalizedResponse) SetTryDuration(d time.Duration) {
	if r == nil {
		return
	}
	r.tryDuration = d
	r.tried = true
}

func (r *NormalizedResponse) SetDuration(dur time.Duration) {
	if r == nil {
		return
	}
	r.duration = dur
}

func (r *NormalizedResponse) Attempts() int {
	if r == nil {
		return 0
	}
	v, ok := r.attempts.Load().(int)
	if !ok {
		return 0
	}
	return v
}

func (r *NormalizedResponse) SetAttempts(attempts int) *NormalizedResponse {
	r.attempts.Store(attempts)
	return r
}

func (r *NormalizedResponse) Retries() int {
	if r == nil {
		return 0
	}
	v, ok := r.retries.Load().(int)
	if !ok {
		return 0
	}
	return v
}

func (r *NormalizedResponse) SetRetries(retries int) *NormalizedResponse {
	r.retries.Store(retries)
	return r
}

func (r *NormalizedResponse) Hedges() int {
	if r == nil {
		return 0
	}
	v, ok := r.hedges.Load().(int)
	if !ok {
		return 0
	}
	return v
}

func (r *NormalizedResponse) SetHedges(hedges int) *NormalizedResponse {
	r.hedges.Store(hedges)
	return r
}

func (r *NormalizedResponse) Upstream() Upstream {
	if r == nil {
		return nil
	}
	upstream := r.upstream.Load()
	if upstream == nil {
		return nil
	}

	return upstream.(Upstream)
}

func (r *NormalizedResponse) UpstreamId() string {
	if r == nil {
		return ""
	}
	upstream := r.upstream.Load()
	if upstream == nil {
		return ""
	}

	up := upstream.(Upstream)
	if up.Config() == nil {
		return ""
	}

	return up.Id()
}

func (r *NormalizedResponse) SetUpstream(upstream Upstream) *NormalizedResponse {
	if r == nil {
		return r
	}

	if upstream != nil {
		r.upstream.Store(upstream)
	}
	return r
}

// The vendor and upstream labels of a response that no upstream gave, in the
// network request metrics. Each names the part of eRPC that answered.
const (
	// SourceCache: a cache connector.
	SourceCache = "<cache>"
	// SourceHead: the network's head, such as eth_blockNumber, getSlot, or
	// null for a block no upstream serves yet.
	SourceHead = "<head>"
	// SourceTracker: eRPC's chain tracker held memory or peer mesh store
	// answering receipts/logs without hitting an upstream.
	SourceTracker = "<tracker>"
	// SourceLocal: eRPC's own answer to a method whose answer no upstream
	// decides, such as eth_chainId or net_version.
	SourceLocal = "<local>"
	// SourceStatic: a network's configured staticResponses.
	SourceStatic = "<static>"
	// SourceSplit: the merged answers of a request's sub-requests, such as a
	// split eth_getLogs or trace_filter.
	SourceSplit = "<split>"
	// SourceQuery: a page of an eth_query* request.
	SourceQuery = "<query>"
	// SourceIdempotent: eth_sendRawTransaction answered with the hash of a
	// transaction the network already knows.
	SourceIdempotent = "<idempotent>"
	// SourceErpc: any other response eRPC built itself.
	SourceErpc = "<erpc>"
)

// SetSource names the part of eRPC that built r, one of the Source* labels,
// when no upstream gave it.
func (r *NormalizedResponse) SetSource(source string) *NormalizedResponse {
	if r == nil || source == "" {
		return r
	}
	r.source.Store(&source)
	return r
}

// SourceLabels returns the vendor and upstream labels of what answered r: the
// cache, the upstream, or the part of eRPC that built it.
func (r *NormalizedResponse) SourceLabels() (vendor, upstreamId string) {
	if r.FromCache() {
		return SourceCache, SourceCache
	}
	if up := r.Upstream(); up != nil {
		return up.VendorName(), up.Id()
	}
	if r != nil {
		if s := r.source.Load(); s != nil {
			return *s, *s
		}
	}
	return SourceErpc, SourceErpc
}

// WithSourceOf gives r the upstream, cache mark and source of src: who
// answered src answered r.
func (r *NormalizedResponse) WithSourceOf(src *NormalizedResponse) *NormalizedResponse {
	if r == nil || src == nil {
		return r
	}
	r.SetUpstream(src.Upstream())
	r.SetFromCache(src.FromCache())
	if s := src.source.Load(); s != nil {
		r.source.Store(s)
	}
	return r
}

func (r *NormalizedResponse) WithRequest(req *NormalizedRequest) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.Lock()
	defer r.Unlock()
	r.request = req
	return r
}

func (r *NormalizedResponse) WithFromCache(fromCache bool) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.fromCache.Store(fromCache)
	return r
}

// WithFinality explicitly sets the finality of the response, bypassing the
// automatic derivation logic. Use this when constructing synthetic responses
// (e.g. in tests or direct cache seeding) where the normal upstream/network
// inference is not available.
func (r *NormalizedResponse) WithFinality(f DataFinalityState) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.finality.Store(f)
	return r
}

// HasParsedJsonRpcResponse reports whether JsonRpcResponse has already been
// parsed without triggering a blocking body read.
func (r *NormalizedResponse) HasParsedJsonRpcResponse() bool {
	return r != nil && r.jsonRpcResponse.Load() != nil
}

func (r *NormalizedResponse) JsonRpcResponse(ctx ...context.Context) (*JsonRpcResponse, error) {
	if len(ctx) > 0 {
		_, span := StartDetailSpan(ctx[0], "Response.ResolveJsonRpc")
		defer span.End()
	}

	if r == nil {
		return nil, nil
	}

	// Check if already parsed
	if jrr := r.jsonRpcResponse.Load(); jrr != nil {
		return jrr, nil
	}

	// Ensure parsing happens only once
	r.parseOnce.Do(func() {
		// Coordinate with Release(): hold a read lock while parsing
		r.bodyMu.RLock()
		defer r.bodyMu.RUnlock()

		// Snapshot current body/expected size safely
		r.Lock()
		body := r.body
		expectedSize := r.expectedSize
		r.Unlock()

		jrr := &JsonRpcResponse{}
		if body != nil {
			err := jrr.ParseFromStream(ctx, body, expectedSize)
			if err != nil {
				jrr.Error = NewErrJsonRpcExceptionExternal(
					int(JsonRpcErrorParseException),
					fmt.Sprintf("cannot parse json-rpc response: %s", err.Error()),
					jrr.GetResultString(),
				)
			}
			// Parsing succeeded: eagerly close and clear body to release gzip/flate buffers ASAP
			r.closeBodyOnce()
		} else {
			// No body to parse - this shouldn't happen in normal flow
			// but we need to handle it gracefully
			jrr.Error = NewErrJsonRpcExceptionExternal(
				int(JsonRpcErrorParseException),
				"no body available to parse JsonRpcResponse",
				"",
			)
		}
		r.jsonRpcResponse.Store(jrr)
	})

	return r.jsonRpcResponse.Load(), nil
}

func (r *NormalizedResponse) WithBody(body io.ReadCloser) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.Lock()
	defer r.Unlock()
	r.body = body
	return r
}

func (r *NormalizedResponse) WithExpectedSize(expectedSize int) *NormalizedResponse {
	if r == nil {
		return r
	}
	r.Lock()
	defer r.Unlock()
	r.expectedSize = expectedSize
	return r
}

// AddRef increments the number of pending operations that use this response.
// Call DoneRef when the operation ends so Release can free resources safely.
func (r *NormalizedResponse) AddRef() {
	if r == nil {
		return
	}
	r.pendingOps.Add(1)
}

// DoneRef decrements the number of pending operations that use this response.
func (r *NormalizedResponse) DoneRef() {
	if r == nil {
		return
	}
	r.pendingOps.Done()
}

func (r *NormalizedResponse) WithJsonRpcResponse(jrr *JsonRpcResponse) *NormalizedResponse {
	r.jsonRpcResponse.Store(jrr)
	return r
}

func (r *NormalizedResponse) Request() *NormalizedRequest {
	if r == nil {
		return nil
	}
	r.RLock()
	defer r.RUnlock()
	return r.request
}

// MarkIntegrityRejected flags this response as rejected by a content-integrity
// check — see the field comment; SetLastValidResponse refuses marked responses.
func (r *NormalizedResponse) MarkIntegrityRejected() {
	if r != nil {
		r.integrityRejected.Store(true)
	}
}

// IsIntegrityRejected reports whether a content-integrity check rejected this
// response.
func (r *NormalizedResponse) IsIntegrityRejected() bool {
	return r != nil && r.integrityRejected.Load()
}

// ResultPresence classifies this response's JSON-RPC result into ResultPresent,
// ResultEmptySet, or ResultAbsent using the originating request's RPC method.
func (r *NormalizedResponse) ResultPresence(ctx ...context.Context) ResultPresence {
	if r == nil {
		return ResultAbsent
	}
	jrr, err := r.JsonRpcResponse(ctx...)
	if err != nil {
		return ResultPresent
	}
	if jrr == nil {
		return ResultAbsent
	}
	method := ""
	if req := r.Request(); req != nil {
		method, _ = req.Method()
	}
	return jrr.ResultPresence(method, ctx...)
}

func (r *NormalizedResponse) IsObjectNull(ctx ...context.Context) bool {
	if r == nil {
		return true
	}

	jrr, _ := r.JsonRpcResponse(ctx...)
	if jrr == nil {
		return true
	}

	if len(ctx) > 0 {
		_, span := StartDetailSpan(ctx[0], "Response.IsObjectNull")
		defer span.End()
	}

	jrr.errMu.RLock()
	defer jrr.errMu.RUnlock()
	jrr.resultMu.RLock()
	defer jrr.resultMu.RUnlock()

	if len(jrr.result) == 0 && jrr.Error == nil && jrr.ID() == 0 {
		return true
	}

	return false
}

func (r *NormalizedResponse) MarshalJSON() ([]byte, error) {
	if jrr := r.jsonRpcResponse.Load(); jrr != nil {
		return SonicCfg.Marshal(jrr)
	}

	return nil, nil
}

func (r *NormalizedResponse) WriteTo(w io.Writer) (n int64, err error) {
	if r == nil {
		return 0, fmt.Errorf("unexpected nil response when calling NormalizedResponse.WriteTo")
	}

	if jrr := r.jsonRpcResponse.Load(); jrr != nil {
		return jrr.WriteTo(w)
	}

	return 0, fmt.Errorf("unexpected empty response when calling NormalizedResponse.WriteTo")
}

func (r *NormalizedResponse) Release() {
	if r == nil {
		return
	}

	r.releaseOnce.Do(func() {
		// Wait for all pending background operations (e.g., cache set) to complete
		// before freeing heavy buffers.
		r.pendingOps.Wait()

		// Clear these synchronously (fast, no I/O)
		r.Lock()
		if jrr := r.jsonRpcResponse.Load(); jrr != nil {
			jrr.Free()
		}
		r.jsonRpcResponse.Store(nil)
		if r.request != nil {
			r.request = nil
		}
		r.Unlock()

		// Close the body exactly once and only after parsing completes
		r.bodyMu.Lock()
		r.closeBodyOnce()
		r.bodyMu.Unlock()
	})
}

// closeBodyOnce closes and detaches the response body exactly once.
func (r *NormalizedResponse) closeBodyOnce() {
	if r == nil {
		return
	}
	r.bodyOnce.Do(func() {
		// Detach under lock first
		r.Lock()
		body := r.body
		r.body = nil
		r.Unlock()
		if body != nil {
			if err := body.Close(); err != nil {
				if r.request != nil && r.request.network != nil {
					lg := r.request.network.Logger()
					if IsClientDisconnect(err) {
						lg.Debug().Err(err).Msg("response body close on canceled request")
					} else {
						lg.Warn().Err(err).Msg("failed to close response body")
					}
				}
			}
		}
	})
}

func (r *NormalizedResponse) MarshalZerologObject(e *zerolog.Event) {
	if r == nil {
		return
	}

	fromCache := r.fromCache.Load()
	upstream := r.upstream.Load()

	e.Bool("fromCache", fromCache)
	e.Int("attempts", r.Attempts())
	e.Int("retries", r.Retries())
	e.Int("hedges", r.Hedges())
	e.Interface("evmBlockRef", r.evmBlockRef.Load())
	e.Interface("evmBlockNumber", r.evmBlockNumber.Load())

	if upstream != nil {
		up := upstream.(Upstream)
		if up.Config() != nil {
			e.Str("upstream", up.Id())
		} else {
			e.Str("upstream", fmt.Sprintf("%p", up))
		}
	} else {
		e.Str("upstream", "nil")
	}

	jrr := r.jsonRpcResponse.Load()
	if jrr != nil {
		e.Object("jsonRpc", jrr)
	}
}

func (r *NormalizedResponse) Hash(ctx ...context.Context) (string, error) {
	if r == nil {
		return "", nil
	}

	jrr, err := r.JsonRpcResponse(ctx...)
	if err != nil {
		return "", err
	}

	method := ""
	if req := r.Request(); req != nil {
		method, _ = req.Method()
	}
	return jrr.CanonicalHashForMethod(method, ctx...)
}

func (r *NormalizedResponse) HashWithIgnoredFields(ignoreFields []string, ctx ...context.Context) (string, error) {
	if r == nil {
		return "", nil
	}

	jrr, err := r.JsonRpcResponse(ctx...)
	if err != nil {
		return "", err
	}

	method := ""
	if req := r.Request(); req != nil {
		method, _ = req.Method()
	}
	return jrr.CanonicalHashWithIgnoredFieldsForMethod(method, ignoreFields, ctx...)
}

func (r *NormalizedResponse) Size(ctx ...context.Context) (int, error) {
	if r == nil {
		return 0, nil
	}

	jrr, err := r.JsonRpcResponse(ctx...)
	if err != nil {
		return 0, err
	}

	return jrr.Size(ctx...)
}

// CopyResponseForRequest creates a copy of the response for another request
// We use references for underlying Result and Error fields to save memory.
func CopyResponseForRequest(ctx context.Context, resp *NormalizedResponse, req *NormalizedRequest) (*NormalizedResponse, error) {
	req.RLockWithTrace(ctx)
	defer req.RUnlock()

	if resp == nil {
		return nil, nil
	}

	resp.RLockWithTrace(ctx)
	defer resp.RUnlock()

	r := NewNormalizedResponse()
	r.WithRequest(req)
	r.WithSourceOf(resp)
	r.SetCacheable(resp.Cacheable())
	r.SetAttempts(resp.Attempts())
	r.SetRetries(resp.Retries())
	r.SetHedges(resp.Hedges())
	r.SetEvmBlockRef(resp.EvmBlockRef())
	r.SetEvmBlockNumber(resp.EvmBlockNumber())

	// Try to load the already–parsed JsonRpcResponse from the original response.
	ejrr := resp.jsonRpcResponse.Load()
	// If the original response has not yet been parsed (common with multiplexed
	// requests), parse it now so that we can clone a *complete* JsonRpcResponse.
	if ejrr == nil {
		parsedJrr, err := resp.JsonRpcResponse(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to parse original response: %w", err)
		}
		// Use the parsed response directly instead of loading from atomic pointer
		// This avoids race conditions where the parsing might have failed
		ejrr = parsedJrr
	}

	if ejrr == nil {
		return nil, fmt.Errorf("cannot copy original response since jsonRpcResponse is nil")
	}

	// Use request ID because the multiplexed upstream call may carry a
	// different ID.
	jrr, err := ejrr.Clone()
	if err != nil {
		return nil, err
	}

	jrq := req.jsonRpcRequest.Load()
	if jrq == nil {
		// Fallback to parsing the JSON-RPC request if atomic fast-path isn't populated
		parsedReq, perr := req.JsonRpcRequest(ctx)
		if perr != nil {
			return nil, perr
		}
		jrq = parsedReq
	}
	if jrq == nil {
		return nil, fmt.Errorf("request jsonRpcRequest is nil")
	}
	if err := jrr.SetID(jrq.ID); err != nil {
		return nil, err
	}
	r.WithJsonRpcResponse(jrr)

	return r, nil
}
