package common

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

const (
	CompositeTypeNone                      = "none"
	CompositeTypeLogsSplitOnError          = "logs-split-on-error"
	CompositeTypeTraceFilterSplitOnError   = "trace-filter-split-on-error"
	CompositeTypeTraceFilterSplitProactive = "trace-filter-split-proactive"
	CompositeTypeMulticall3                = "multicall3"
)

const RequestContextKey ContextKey = "rq"
const UpstreamsContextKey ContextKey = "ups"

// Context markers for selection reasons only the spawning executor knows.
// The attempt recorder (upstream tryForward's deferred record) runs at the
// bottom of the failsafe chain and cannot see WHICH executor caused this
// attempt to exist, so fan-out executors tag the context they hand each
// attempt: the consensus executor marks every participant slot
// (consensus_slot) and the network sweep marks its non-first picks (sweep).
// They live here with the other ContextKey constants — request.go is
// excluded from tygo generation, and these keys are server-internal (the
// ContextKey type has no TypeScript counterpart).

// ConsensusSlotContextKey marks a context executing inside one consensus
// participant slot.
const ConsensusSlotContextKey ContextKey = "consensusSlot"

// SweepIterationContextKey marks a context executing a non-first pick of
// the try-all-upstreams sweep within one execution.
const SweepIterationContextKey ContextKey = "sweepIteration"

// WithConsensusSlot returns ctx marked as a consensus participant slot.
func WithConsensusSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, ConsensusSlotContextKey, true)
}

// IsConsensusSlot reports whether ctx executes inside a consensus
// participant slot.
func IsConsensusSlot(ctx context.Context) bool {
	v, _ := ctx.Value(ConsensusSlotContextKey).(bool)
	return v
}

type hedgeSkipTagsContextKey struct{}

// WithHedgeSkipTags attaches upstream tag patterns that a speculative hedge
// attempt (idx > 0) must skip when selecting an upstream. Primary and failover
// attempts do not carry this context value.
func WithHedgeSkipTags(ctx context.Context, tags []string) context.Context {
	if len(tags) == 0 {
		return ctx
	}
	return context.WithValue(ctx, hedgeSkipTagsContextKey{}, tags)
}

// HedgeSkipTagsOf returns the tag patterns to exclude on a speculative hedge
// attempt, or nil for primary / failover attempts.
func HedgeSkipTagsOf(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	tags, _ := ctx.Value(hedgeSkipTagsContextKey{}).([]string)
	return tags
}

// UpstreamMatchesAnyTag reports whether u carries any tag matching any pattern
// in patterns (exact match first, then glob via WildcardMatch).
func UpstreamMatchesAnyTag(u Upstream, patterns []string) bool {
	if u == nil || len(patterns) == 0 {
		return false
	}
	cfg := u.Config()
	if cfg == nil || len(cfg.Tags) == 0 {
		return false
	}
	for _, pat := range patterns {
		for _, t := range cfg.Tags {
			if t == pat {
				return true
			}
			if m, err := WildcardMatch(pat, t); err == nil && m {
				return true
			}
		}
	}
	return false
}

// slotPaceContextKey carries the *SlotPace of one consensus participant slot.
type slotPaceContextKey struct{}

// SlotPace tells a consensus round when one participant slot can next
// answer. A slot is idle while none of its attempts is in flight and the next
// one waits on a timer (a hedge delay or a retry delay); it is busy otherwise.
// The round stops waiting for slots that stay idle past its wait cap: their
// answers could not arrive before the cap ends the round anyway, nor before a
// request timeout that comes first.
type SlotPace struct {
	// idleUntil is when the slot's next attempt starts, in Unix nanoseconds;
	// 0 while an attempt is in flight.
	idleUntil atomic.Int64
	wake      chan<- struct{}
}

// NewSlotPace returns a busy pace that signals wake, without blocking, each
// time the slot goes idle. One wake channel serves every slot of a round.
func NewSlotPace(wake chan<- struct{}) *SlotPace {
	return &SlotPace{wake: wake}
}

// IdleUntil records that the slot starts no attempt before next.
func (p *SlotPace) IdleUntil(next time.Time) {
	if p == nil {
		return
	}
	p.idleUntil.Store(next.UnixNano())
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Busy records that an attempt of the slot is in flight.
func (p *SlotPace) Busy() {
	if p == nil {
		return
	}
	p.idleUntil.Store(0)
}

// IdleThrough reports whether the slot starts no attempt before t.
func (p *SlotPace) IdleThrough(t time.Time) bool {
	v := p.idleUntil.Load()
	return v != 0 && v >= t.UnixNano()
}

// WithSlotPace returns ctx carrying the pace of its consensus slot.
func WithSlotPace(ctx context.Context, p *SlotPace) context.Context {
	return context.WithValue(ctx, slotPaceContextKey{}, p)
}

// SlotPaceOf returns the pace of ctx's consensus slot, or nil.
func SlotPaceOf(ctx context.Context) *SlotPace {
	p, _ := ctx.Value(slotPaceContextKey{}).(*SlotPace)
	return p
}

// SlotSeat records when one consensus participant slot is seated: it has
// committed its first attempt to an upstream, or found none to ask. Slots
// pick their upstreams concurrently, so until every eagerly-spawned slot of a
// round is seated, the upstreams the request holds (Reserved) are only part of
// the round: a slot whose upstream answers first may look before a sibling has
// picked. AwaitRound lets a slot judge the round's whole initial participant set.
type SlotSeat struct {
	once  sync.Once
	round *roundSeats
}

// roundSeats counts the eagerly-spawned slots of one round not yet seated.
type roundSeats struct {
	unseated atomic.Int32
	seated   chan struct{}
}

// NewRoundSeats returns one seat per eagerly-spawned slot of a round of n slots.
func NewRoundSeats(n int) []*SlotSeat {
	round := &roundSeats{seated: make(chan struct{})}
	round.unseated.Store(int32(n))
	if n <= 0 {
		close(round.seated)
	}
	seats := make([]*SlotSeat, n)
	for i := range seats {
		seats[i] = &SlotSeat{round: round}
	}
	return seats
}

// Take records that the slot is seated. Calls after the first do nothing.
func (s *SlotSeat) Take() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.round.unseated.Add(-1) == 0 {
			close(s.round.seated)
		}
	})
}

// AwaitRound waits until every eagerly-spawned slot of the round is seated or
// ctx ends, and reports whether the round is seated. Outside a round (nil) it
// returns true at once.
func (s *SlotSeat) AwaitRound(ctx context.Context) bool {
	if s == nil {
		return true
	}
	select {
	case <-s.round.seated:
		return true
	case <-ctx.Done():
		return false
	}
}

// slotSeatContextKey carries the *SlotSeat of one consensus participant slot.
type slotSeatContextKey struct{}

// WithSlotSeat returns ctx carrying the seat of its consensus slot.
func WithSlotSeat(ctx context.Context, s *SlotSeat) context.Context {
	return context.WithValue(ctx, slotSeatContextKey{}, s)
}

// SlotSeatOf returns the seat of ctx's consensus slot, or nil.
func SlotSeatOf(ctx context.Context) *SlotSeat {
	s, _ := ctx.Value(slotSeatContextKey{}).(*SlotSeat)
	return s
}

// WithSweepIteration returns ctx marked as a non-first sweep pick.
func WithSweepIteration(ctx context.Context) context.Context {
	return context.WithValue(ctx, SweepIterationContextKey, true)
}

// IsSweepIteration reports whether ctx executes a non-first pick of the
// try-all-upstreams sweep.
func IsSweepIteration(ctx context.Context) bool {
	v, _ := ctx.Value(SweepIterationContextKey).(bool)
	return v
}

// wireParamsContextKey carries the JSON-RPC params one upstream attempt sends
// for one request in place of its own. The request keeps its params, so the
// cache key, response binding and every other upstream see the original question.
type wireParamsContextKey struct{}

// wireParams binds the override to its request: any other request sent with a
// derived ctx on the same attempt (a probe, a state poll) keeps its own params.
type wireParams struct {
	req    *NormalizedRequest
	params []interface{}
}

// WithWireParams returns ctx whose upstream attempt sends params for req on the wire.
func WithWireParams(ctx context.Context, req *NormalizedRequest, params []interface{}) context.Context {
	return context.WithValue(ctx, wireParamsContextKey{}, wireParams{req: req, params: params})
}

// WireParams returns the params an upstream client sends for req under ctx:
// the attempt's override for exactly req when set, else req's own params.
func WireParams(ctx context.Context, req *NormalizedRequest, params []interface{}) []interface{} {
	if w, ok := ctx.Value(wireParamsContextKey{}).(wireParams); ok && w.req == req {
		return w.params
	}
	return params
}

type directiveKeyNames struct {
	header string
	query  string
}

const (
	headerDirectiveRetryEmpty                 = "X-ERPC-Retry-Empty"
	headerDirectiveRetryPending               = "X-ERPC-Retry-Pending"
	headerDirectiveSkipCacheRead              = "X-ERPC-Skip-Cache-Read"
	headerDirectiveUseUpstream                = "X-ERPC-Use-Upstream"
	headerDirectiveSkipInterpolation          = "X-ERPC-Skip-Interpolation"
	headerDirectiveSkipConsensus              = "X-ERPC-Skip-Consensus"
	headerDirectiveEnforceHighestBlock        = "X-ERPC-Enforce-Highest-Block"
	headerDirectiveEnforceGetLogsRange        = "X-ERPC-Enforce-GetLogs-Range"
	headerDirectiveEnforceNonNullTaggedBlocks = "X-ERPC-Enforce-Non-Null-Tagged-Blocks"
	headerDirectiveIntegrity                  = "X-ERPC-Integrity"
)

// HeaderUserId is the request header erpc reads as the caller's user identity
// when a project enables ProjectConfig.TrustUserIdHeader. It lets a deployment
// that authenticates callers *in front of* erpc (e.g. an API gateway) attribute
// erpc's per-user metrics and logs without erpc performing auth itself. erpc
// does NOT validate the value — the gateway is trusted to set it and to strip
// any client-supplied copy. See [NormalizedRequest.SetUserFromTrustedHeaders].
const HeaderUserId = "X-ERPC-User-Id"

// HeaderRateLimitBudget is the optional request header erpc reads as the
// caller's rate-limit budget ID when a project enables
// ProjectConfig.TrustUserIdHeader and no auth strategy resolved a user. It lets
// a trusted front-door proxy forward a caller's budget name so budget-scoped
// request policies (such as per-budget getLogsMaxAllowedRange overrides) apply
// without duplicating user lists in YAML. erpc does NOT validate the value —
// the proxy must strip any client-supplied copy.
const HeaderRateLimitBudget = "X-ERPC-Rate-Limit-Budget"

const (
	queryDirectiveRetryEmpty                 = "retry-empty"
	queryDirectiveRetryPending               = "retry-pending"
	queryDirectiveSkipCacheRead              = "skip-cache-read"
	queryDirectiveUseUpstream                = "use-upstream"
	queryDirectiveSkipInterpolation          = "skip-interpolation"
	queryDirectiveSkipConsensus              = "skip-consensus"
	queryDirectiveEnforceHighestBlock        = "enforce-highest-block"
	queryDirectiveEnforceGetLogsRange        = "enforce-getlogs-range"
	queryDirectiveEnforceNonNullTaggedBlocks = "enforce-non-null-tagged-blocks"
	queryDirectiveIntegrity                  = "integrity"
)

var directiveKeyRegistry = []directiveKeyNames{
	{header: headerDirectiveRetryEmpty, query: queryDirectiveRetryEmpty},
	{header: headerDirectiveRetryPending, query: queryDirectiveRetryPending},
	{header: headerDirectiveSkipCacheRead, query: queryDirectiveSkipCacheRead},
	{header: headerDirectiveUseUpstream, query: queryDirectiveUseUpstream},
	{header: headerDirectiveSkipInterpolation, query: queryDirectiveSkipInterpolation},
	{header: headerDirectiveSkipConsensus, query: queryDirectiveSkipConsensus},
	{header: headerDirectiveEnforceHighestBlock, query: queryDirectiveEnforceHighestBlock},
	{header: headerDirectiveEnforceGetLogsRange, query: queryDirectiveEnforceGetLogsRange},
	{header: headerDirectiveEnforceNonNullTaggedBlocks, query: queryDirectiveEnforceNonNullTaggedBlocks},
	{header: headerDirectiveIntegrity, query: queryDirectiveIntegrity},
}

var DenyAllClientDirectives MatcherFunc = func(_ string) bool { return false }

// headerToQueryKey is used to normalize header keys to query keys
var headerToQueryKey map[string]string

func init() {
	headerToQueryKey = make(map[string]string, len(directiveKeyRegistry))
	for _, k := range directiveKeyRegistry {
		headerToQueryKey[k.header] = k.query
	}
}

type RequestDirectives struct {
	// Instruct the proxy to retry if response from the upstream appears to be empty
	// indicating missing or non-synced data (empty array for logs, null for block, null for tx receipt, etc).
	// By default this value is "false" – meaning empty responses will NOT be retried unless explicitly
	// enabled via project/network directive defaults or incoming HTTP header / query parameter.
	RetryEmpty bool `json:"retryEmpty"`

	// Instruct the proxy to retry if response from the upstream appears to be a pending tx,
	// for example when blockNumber/blockHash are still null.
	// This value is "true" by default, to give a chance to receive the full TX.
	// If you intentionally require to get pending TX data immediately without waiting,
	// you can set this value to "false" via Headers.
	RetryPending bool `json:"retryPending"`

	// Instruct the proxy to skip cache reads for example to force freshness,
	// or override some cache corruption.
	// Accepts "true" to skip all, "false" or "" to skip none,
	// or a connector ID pattern (e.g. "redis*", "memory*|dynamo*") to skip specific cache drivers.
	SkipCacheRead string `json:"skipCacheRead"`

	// Instruct the proxy to forward the request to a specific upstream(s) only.
	// Value can use "*" star char as a wildcard to target multiple upstreams.
	// For example "alchemy" or "my-own-*", etc.
	UseUpstream string `json:"useUpstream,omitempty"`

	// Instruct the proxy to bypass method exclusion checks.
	ByPassMethodExclusion bool `json:"-"`

	// UpstreamPolicies says whose request it is and which upstream failsafe
	// policies apply: a client's (UpstreamPoliciesConfigured) or eRPC's own
	// (any other), which matches failsafe request kind "internal" and whose
	// answer the integrity engine checks against held data only. Never set
	// from HTTP headers.
	UpstreamPolicies UpstreamPolicies `json:"-"`

	// DeferIntegrity: the upstream attempt skips the integrity checks; the
	// caller runs them on the answer it takes (a chain tracker receipts
	// fetch hands the answer to waiting client checks first, spec §11).
	// Never set from HTTP headers.
	DeferIntegrity bool `json:"-"`

	// Instruct the normalization layer to avoid mutating JSON-RPC params for block tag interpolation.
	// When true, the system will still compute and cache block references (for finality/metrics),
	// but will NOT replace tags like "latest"/"finalized" with hex numbers in outbound requests.
	SkipInterpolation bool `json:"skipInterpolation"`

	// Instruct the proxy to bypass the consensus policy for this request and
	// route through the standard retry+hedge+breaker+timeout path instead.
	// Retry, hedge, breaker, and timeout policies still apply — only the
	// consensus dispute / agreement step is skipped. Useful when the caller
	// has its own correctness checks downstream and prefers first-response
	// latency over multi-upstream agreement.
	SkipConsensus bool `json:"skipConsensus"`

	// Validation: Block Integrity (consumed by the EVM block/getLogs hooks; not
	// part of the data-integrity module).
	EnforceHighestBlock        bool `json:"enforceHighestBlock,omitempty"`
	EnforceGetLogsBlockRange   bool `json:"enforceGetLogsBlockRange,omitempty"`
	EnforceNonNullTaggedBlocks bool `json:"enforceNonNullTaggedBlocks,omitempty"`

	// IntegritySelector is the per-request data-integrity selection from the
	// X-ERPC-Integrity header / integrity query param. It is a bare word — a
	// level (off/intrinsic/corroborated/authoritative) or a configured profile
	// name. Honored only when the effective integrity headerMode permits it.
	IntegritySelector string `json:"integritySelector,omitempty"`
}

// UpstreamPolicies selects the upstream failsafe policies a request takes.
type UpstreamPolicies uint8

const (
	// UpstreamPoliciesConfigured: every configured policy; client traffic.
	UpstreamPoliciesConfigured UpstreamPolicies = iota
	// UpstreamPoliciesTimeoutOnly: subscription calls, state-poller and
	// chainId probes, integrity state probes. No network or upstream retry
	// or hedge, which would send a subscribe twice, and no breaker, so
	// probing a down vendor never opens one clients depend on; the
	// per-attempt timeout applies.
	UpstreamPoliciesTimeoutOnly
	// UpstreamPoliciesTracker: chain tracker fetches. No configured policy
	// applies; an open breaker refuses them, and they never feed it, so
	// tracker load cannot open a breaker that blocks clients.
	UpstreamPoliciesTracker
	// UpstreamPoliciesTrackerFill: catch-up tracker fetches. As
	// UpstreamPoliciesTracker, and they take an upstream rate permit only
	// while the budget stays more than half free, so they yield to clients.
	UpstreamPoliciesTrackerFill
	// UpstreamPoliciesHeadAsk: a head Ask's fetch of latest. As
	// UpstreamPoliciesTimeoutOnly, and it takes no upstream rate permit:
	// client load at a budget never stalls a head (spec §6.8).
	UpstreamPoliciesHeadAsk
)

// NewProbeRequest is a request an upstream's own state poller or chainId
// probe sends: UpstreamPoliciesTimeoutOnly and AgentNameProbe.
func NewProbeRequest(body []byte) *NormalizedRequest {
	r := NewNormalizedRequest(body)
	r.SetAgentName(AgentNameProbe)
	r.SetDirectives(&RequestDirectives{UpstreamPolicies: UpstreamPoliciesTimeoutOnly})
	return r
}

func (d *RequestDirectives) Clone() *RequestDirectives {
	if d == nil {
		return &RequestDirectives{}
	}
	return &RequestDirectives{
		RetryEmpty:                 d.RetryEmpty,
		RetryPending:               d.RetryPending,
		SkipCacheRead:              d.SkipCacheRead,
		UseUpstream:                d.UseUpstream,
		ByPassMethodExclusion:      d.ByPassMethodExclusion,
		SkipInterpolation:          d.SkipInterpolation,
		SkipConsensus:              d.SkipConsensus,
		EnforceHighestBlock:        d.EnforceHighestBlock,
		EnforceGetLogsBlockRange:   d.EnforceGetLogsBlockRange,
		EnforceNonNullTaggedBlocks: d.EnforceNonNullTaggedBlocks,
		IntegritySelector:          d.IntegritySelector,
	}
}

type NormalizedRequest struct {
	sync.RWMutex

	network        Network
	cacheDal       CacheDAL
	body           []byte
	ForwardHeaders http.Header

	directives                  *RequestDirectives
	allowClientDirectiveMatcher MatcherFunc
	jsonRpcRequest              atomic.Pointer[JsonRpcRequest]
	// parseMu serializes the one parse of body into jsonRpcRequest. Hedge and
	// consensus fan-out share a request, so without it two goroutines can both
	// miss the cache and read body while a third releases it.
	parseMu     sync.Mutex
	bodyCleared atomic.Bool

	// Upstream selection fields - protected by upstreamMutex
	upstreamMutex    sync.Mutex
	UpstreamIdx      uint32
	ErrorsByUpstream sync.Map
	// Upstream -> its latest block when the ErrorsByUpstream entry was stored.
	// Wrong-empty accounting needs the head at answer time: by the time the
	// request ends, a lagging upstream may have caught up.
	headsAtError sync.Map

	// Fields for centralized upstream management
	upstreamList        []Upstream // Available upstreams for this request (post-selection)
	networkUpstreamList []Upstream // Unfiltered network registry — consensus-policy fail-closed helpers
	networkUpstreamsSet bool       // true after SetNetworkUpstreams (even if the snapshot is empty)
	ConsumedUpstreams   *sync.Map  // Tracks upstreams that provided valid responses

	// escalatedToFallbacks makes the per-request fallback escape happen at
	// most once across retries and hedges.
	escalatedToFallbacks atomic.Bool
	// nullTxSettled records that nullSweep has corroborated a null transaction
	// lookup (either by reaching the configured quorum of tip-synced full-history
	// endpoints, or by exhausting every unique canonical endpoint without
	// transient peer errors).
	nullTxSettled atomic.Bool

	lastValidResponse         atomic.Pointer[NormalizedResponse]
	integrityCaught           atomic.Bool  // an integrity check rejected a response during this request
	integrityRejectedCheck    atomic.Value // id of the last check that rejected (the "why")
	integrityRejectedFinality atomic.Value // finality of the last rejected block (for saved/failed metric)
	// integrityFallback holds the newest FALLBACK-ELIGIBLE original: a response
	// a recordOnly verdict flagged, escalated to a rejection only so the
	// failsafe could hunt a validated replacement. If the hunt exhausts,
	// project.Forward serves this instead of an error.
	integrityFallback   atomic.Pointer[IntegrityFallback]
	integrityOverheadNs atomic.Int64 // ns the request waited on integrity checks + aux force-fetches
	lastUpstream        atomic.Value
	evmBlockRef         atomic.Value
	evmBlockNumber      atomic.Value
	// evmHead is the lane's Head this request took once (spec §7).
	evmHead atomic.Pointer[EvmHead]
	// evmWirePinHeight records the explicit block height pinned onto the wire
	// by evm.PinLatestTag (WithWireParams) without altering parsed params, so
	// error-path shadow mirroring can reuse the actual attempted wire pin.
	evmWirePinHeight atomic.Int64
	// svmScanPageLimit records the target normalized page length when
	// projectPreForward_scanCursor rewinds paginationKey on a limit-bearing
	// V2 scan request (0 when no trim cap applies).
	svmScanPageLimit atomic.Int64
	// headRefusal is the refusal rule's verdict for its block (spec §6.4).
	headRefusal atomic.Pointer[HeadRefusal]
	// evmPinned is whether the view pinned its block when first asked
	// (EvmPinned).
	evmPinned atomic.Int32
	// tagStateSkips are the upstreams the tag-state gate skips for this
	// request (spec §6.11); nil unless it is a family-3 tag request.
	tagStateSkips atomic.Pointer[map[string]bool]

	compositeType   atomic.Value // Type of composite request (e.g., "logs-split")
	parentRequestId atomic.Value // ID of the parent request (for sub-requests)

	finality atomic.Value // Cached finality state

	user atomic.Value

	// Cached agent information to avoid recalculation
	agentName atomic.Value // Cached agent name from User-Agent

	// Resolved client IP (set by HTTP ingress using trusted forwarders)
	clientIP atomic.Value

	// The client batch this request came in; nil outside a batch.
	clientBatch atomic.Pointer[ClientBatch]

	// Per-request execution counters; lazy-init via execStateHolder.
	execStateHolder execStateHolder
}

// ExecState returns the per-request execution counters. Lazy-init on
// first access — callers may invoke this concurrently.
func (r *NormalizedRequest) ExecState() *ExecState {
	if r == nil {
		return nil
	}
	return r.execStateHolder.get()
}

// CreditUnitsTotal returns the total vendor credit units this request has
// accrued across every upstream attempt (retries / hedges / consensus
// included). Thread-safe. See ExecState.CreditUnitsTotal.
func (r *NormalizedRequest) CreditUnitsTotal() int64 {
	if r == nil {
		return 0
	}
	return r.ExecState().CreditUnitsTotal()
}

// CreditUnitsByVendor returns this request's per-vendor credit-unit totals,
// summed across all attempts against each vendor. Nil when nothing has
// accrued. Thread-safe. See ExecState.CreditUnitsByVendor.
func (r *NormalizedRequest) CreditUnitsByVendor() map[string]int64 {
	if r == nil {
		return nil
	}
	return r.ExecState().CreditUnitsByVendor()
}

// UpstreamPolicies returns which upstream failsafe policies apply to r.
func (r *NormalizedRequest) UpstreamPolicies() UpstreamPolicies {
	if r == nil {
		return UpstreamPoliciesConfigured
	}
	d := r.Directives()
	if d == nil {
		return UpstreamPoliciesConfigured
	}
	return d.UpstreamPolicies
}

func NewNormalizedRequest(body []byte) *NormalizedRequest {
	nr := &NormalizedRequest{
		body:       body,
		directives: nil,
	}
	nr.compositeType.Store(CompositeTypeNone)
	return nr
}

func NewNormalizedRequestFromJsonRpcRequest(jsonRpcRequest *JsonRpcRequest) *NormalizedRequest {
	nr := &NormalizedRequest{
		directives: nil,
	}
	nr.jsonRpcRequest.Store(jsonRpcRequest)
	nr.compositeType.Store(CompositeTypeNone)
	return nr
}

func (r *NormalizedRequest) SetUser(user *User) {
	if r == nil || user == nil {
		return
	}
	r.user.Store(user)
}

// SetUserFromTrustedHeader assigns the request's user identity from a value
// supplied by a trusted upstream (the [HeaderUserId] header). Equivalent to
// SetUserFromTrustedHeaders(value, "").
func (r *NormalizedRequest) SetUserFromTrustedHeader(value string) {
	r.SetUserFromTrustedHeaders(value, "")
}

// SetUserFromTrustedHeaders assigns the request's user identity and optional
// rate-limit budget ID from values supplied by a trusted upstream
// ([HeaderUserId] and [HeaderRateLimitBudget]), for deployments that
// authenticate callers in front of erpc without erpc doing auth. It is a no-op
// when both values are empty (after trimming) or when an auth strategy already
// resolved a user — auth always wins. Strategy capabilities (such as
// AllowClientDirectives) are never set here. erpc does not validate these
// values; gate behind ProjectConfig.TrustUserIdHeader and only trust headers
// from a proxy that strips any client-supplied copy.
func (r *NormalizedRequest) SetUserFromTrustedHeaders(userId, rateLimitBudget string) {
	if r == nil || r.User() != nil {
		return
	}
	userId = strings.TrimSpace(userId)
	rateLimitBudget = strings.TrimSpace(rateLimitBudget)
	if userId == "" && rateLimitBudget == "" {
		return
	}
	r.user.Store(&User{
		Id:              userId,
		RateLimitBudget: rateLimitBudget,
	})
}

func (r *NormalizedRequest) User() *User {
	if r == nil {
		return nil
	}
	if u, ok := r.user.Load().(*User); ok {
		return u
	}
	return nil
}

func (r *NormalizedRequest) SetLastUpstream(upstream Upstream) *NormalizedRequest {
	if r == nil || upstream == nil {
		return r
	}
	r.lastUpstream.Store(upstream)
	return r
}

func (r *NormalizedRequest) LastUpstream() Upstream {
	if r == nil {
		return nil
	}
	if lu := r.lastUpstream.Load(); lu != nil {
		return lu.(Upstream)
	}
	return nil
}

// SetLastValidResponse stores a borrowed reference to the most recent valid response.
// This is a non-owning pointer: the caller that produced the response (upstream Forward,
// consensus executor, etc.) is responsible for its Release(). Overwriting a previous
// LVR does NOT release the old one — the original producer still owns it.
func (r *NormalizedRequest) SetLastValidResponse(ctx context.Context, nrs *NormalizedResponse) bool {
	if r == nil || nrs == nil {
		return false
	}
	// A response a content-integrity check rejected must never (re-)enter the
	// slot: attempts store their response here BEFORE post-forward validation,
	// so without this a hedged corrupt body could be re-served after a reject.
	if nrs.IsIntegrityRejected() {
		return false
	}
	// Never save a malformed transaction broadcast acknowledgment (e.g. "0x0",
	// "0x", short base58) as a successful fallback response.
	if method, err := r.Method(); err == nil && IsTxBroadcastMethod(method) {
		if jrr, jerr := nrs.JsonRpcResponse(ctx); jerr != nil || jrr == nil || !IsValidTxBroadcastAck(method, jrr.GetResultBytes()) {
			return false
		}
	}
	newRank := 0
	if !nrs.IsObjectNull(ctx) {
		newRank = nrs.ResultPresence(ctx).Rank()
	}
	for {
		prevLV := r.lastValidResponse.Load()
		prevRank := 0
		if prevLV != nil && !prevLV.IsObjectNull(ctx) {
			prevRank = prevLV.ResultPresence(ctx).Rank()
		}
		if newRank < prevRank {
			return false
		}
		if r.lastValidResponse.CompareAndSwap(prevLV, nrs) {
			if !nrs.IsObjectNull(ctx) {
				ups := nrs.Upstream()
				if ups != nil {
					r.SetLastUpstream(ups)
				}
			}
			return true
		}
	}
}

func (r *NormalizedRequest) LastValidResponse() *NormalizedResponse {
	if r == nil {
		return nil
	}
	return r.lastValidResponse.Load()
}

// ClearLastValidResponse drops the borrowed reference without releasing the response.
// The original producer is responsible for calling Release().
func (r *NormalizedRequest) ClearLastValidResponse() {
	if r == nil {
		return
	}
	r.lastValidResponse.Store(nil)
}

// ClearLastValidResponseIf drops the last-valid-response only when it IS the
// given (rejected) response. Reject paths must use this instead of the
// unconditional clear: with hedged attempts in flight, an unconditional clear
// can drop a concurrently-stored VALID response from another attempt.
func (r *NormalizedRequest) ClearLastValidResponseIf(rejected *NormalizedResponse) {
	if r == nil || rejected == nil {
		return
	}
	r.lastValidResponse.CompareAndSwap(rejected, nil)
}

// MarkIntegrityCaught records that integrity check `checkID` rejected a response
// during this request. Read at the end via IntegrityCaught (saved vs failed) and
// IntegrityRejectedCheck (the "why").
func (r *NormalizedRequest) MarkIntegrityCaught(checkID, finality string) {
	if r != nil {
		r.integrityCaught.Store(true)
		if checkID != "" {
			r.integrityRejectedCheck.Store(checkID)
		}
		if finality != "" {
			r.integrityRejectedFinality.Store(finality)
		}
	}
}

// IntegrityCaught reports whether an integrity check rejected at least one
// response during this request.
func (r *NormalizedRequest) IntegrityCaught() bool {
	return r != nil && r.integrityCaught.Load()
}

// IntegrityFallback is a flagged-but-serveable original response stashed by a
// fallback-eligible integrity rejection (recordOnly verdict escalated by
// autoCorrectWhenPossible), plus the violation metadata a fallback serve is
// recorded with.
type IntegrityFallback struct {
	Response *NormalizedResponse
	CheckID  string
	Finality string
	Reason   string
}

// SetIntegrityFallbackResponse stashes resp as the fallback to serve if no
// upstream produces a validated replacement. The newest stash wins: every
// eligible original satisfies the recordOnly policy equally, and the newest
// is the most likely to be post-reorg.
func (r *NormalizedRequest) SetIntegrityFallbackResponse(resp *NormalizedResponse, checkID, finality, reason string) {
	if r == nil || resp == nil {
		return
	}
	r.integrityFallback.Store(&IntegrityFallback{Response: resp, CheckID: checkID, Finality: finality, Reason: reason})
}

// TakeIntegrityFallbackResponse returns the stashed fallback (nil if none) and
// clears the slot so a fallback is served at most once.
func (r *NormalizedRequest) TakeIntegrityFallbackResponse() *IntegrityFallback {
	if r == nil {
		return nil
	}
	return r.integrityFallback.Swap(nil)
}

// IntegrityRejectedCheck returns the id of the last integrity check that
// rejected during this request (the failure reason), or "" if none.
func (r *NormalizedRequest) IntegrityRejectedCheck() string {
	if r == nil {
		return ""
	}
	if v := r.integrityRejectedCheck.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// IntegrityRejectedFinality returns the finality ("finalized"/"unfinalized"/
// "unknown") of the last block an integrity check rejected during this request,
// or "" if none.
func (r *NormalizedRequest) IntegrityRejectedFinality() string {
	if r == nil {
		return ""
	}
	if v := r.integrityRejectedFinality.Load(); v != nil {
		return v.(string)
	}
	return ""
}

// AddIntegrityOverhead accumulates time the request waited on integrity work
// (data-checks + aux force-fetches). Called once per upstream attempt; the total
// is observed at the end of the request.
func (r *NormalizedRequest) AddIntegrityOverhead(d time.Duration) {
	if r != nil && d > 0 {
		r.integrityOverheadNs.Add(int64(d))
	}
}

// IntegrityOverhead returns the total time the request spent on integrity work.
func (r *NormalizedRequest) IntegrityOverhead() time.Duration {
	if r == nil {
		return 0
	}
	return time.Duration(r.integrityOverheadNs.Load())
}

func (r *NormalizedRequest) Network() Network {
	if r == nil {
		return nil
	}
	return r.network
}

func (r *NormalizedRequest) ID() interface{} {
	if r == nil {
		return nil
	}

	if jrr, _ := r.JsonRpcRequest(); jrr != nil {
		return jrr.ID
	}

	return nil
}

func (r *NormalizedRequest) NetworkId() string {
	if r == nil {
		// For certain requests such as internal eth_chainId requests, network might not be available yet.
		return "n/a"
	}
	r.RLock()
	defer r.RUnlock()
	if r.network == nil {
		return "n/a"
	}
	return r.network.Id()
}

// CacheKeySuffix returns the optional JSON-RPC cache partition-key suffix
// configured on this request's network, or "" when unset / no network.
func (r *NormalizedRequest) CacheKeySuffix() string {
	if r == nil {
		return ""
	}
	r.RLock()
	defer r.RUnlock()
	if r.network == nil {
		return ""
	}
	cfg := r.network.Config()
	if cfg == nil {
		return ""
	}
	return cfg.CacheKeySuffix
}

// NetworkLabel returns a user-friendly label for the network suitable for metrics.
// It prefers the network alias when available, otherwise falls back to the canonical ID.
func (r *NormalizedRequest) NetworkLabel() string {
	if r == nil {
		return "n/a"
	}
	r.RLock()
	defer r.RUnlock()
	if r.network == nil {
		return "n/a"
	}
	lbl := r.network.Label()
	if lbl != "" {
		return lbl
	}
	return r.network.Id()
}

func (r *NormalizedRequest) SetNetwork(network Network) {
	r.Lock()
	defer r.Unlock()
	r.network = network
}

func (r *NormalizedRequest) SetCacheDal(cacheDal CacheDAL) {
	r.Lock()
	defer r.Unlock()
	r.cacheDal = cacheDal
}

func (r *NormalizedRequest) CacheDal() CacheDAL {
	if r == nil {
		return nil
	}
	r.RLock()
	defer r.RUnlock()
	return r.cacheDal
}

func (r *NormalizedRequest) SetDirectives(directives *RequestDirectives) {
	if r == nil {
		return
	}
	r.Lock()
	defer r.Unlock()
	r.directives = directives
}

func (r *NormalizedRequest) SetAllowClientDirectiveMatcher(matcher MatcherFunc) {
	if r == nil {
		return
	}
	r.allowClientDirectiveMatcher = matcher
}

// ApplyDirectiveDefaults applies the default directives from the network configuration.
// It is a no-op if directives have already been populated (by a prior call to
// ApplyDirectiveDefaults, SetDirectives, or EnrichFromHttp). This prevents the
// defensive call in Network.Forward() from overwriting directives that were
// explicitly set via HTTP headers/query params between the http_server's
// ApplyDirectiveDefaults and Network.Forward.
func (r *NormalizedRequest) ApplyDirectiveDefaults(directiveDefaults *DirectiveDefaultsConfig) {
	if directiveDefaults == nil {
		return
	}
	r.Lock()
	defer r.Unlock()

	if r.directives != nil {
		return
	}
	r.directives = &RequestDirectives{}

	if directiveDefaults.RetryEmpty != nil {
		r.directives.RetryEmpty = *directiveDefaults.RetryEmpty
	}
	if directiveDefaults.RetryPending != nil {
		r.directives.RetryPending = *directiveDefaults.RetryPending
	}
	if directiveDefaults.SkipCacheRead != nil {
		switch v := directiveDefaults.SkipCacheRead.(type) {
		case string:
			r.directives.SkipCacheRead = v
		default:
			r.directives.SkipCacheRead = fmt.Sprintf("%v", v)
		}
	}
	if directiveDefaults.UseUpstream != nil {
		r.directives.UseUpstream = *directiveDefaults.UseUpstream
	}
	if directiveDefaults.SkipInterpolation != nil {
		r.directives.SkipInterpolation = *directiveDefaults.SkipInterpolation
	}
	if directiveDefaults.SkipConsensus != nil {
		r.directives.SkipConsensus = *directiveDefaults.SkipConsensus
	}

	// Validation: Block Integrity
	if directiveDefaults.EnforceHighestBlock != nil {
		r.directives.EnforceHighestBlock = *directiveDefaults.EnforceHighestBlock
	}
	if directiveDefaults.EnforceGetLogsBlockRange != nil {
		r.directives.EnforceGetLogsBlockRange = *directiveDefaults.EnforceGetLogsBlockRange
	}
	if directiveDefaults.EnforceNonNullTaggedBlocks != nil {
		r.directives.EnforceNonNullTaggedBlocks = *directiveDefaults.EnforceNonNullTaggedBlocks
	}
	// Data-integrity validation defaults are not applied to request directives:
	// they are translated into the network's integrity config at config-load
	// time (see common/defaults.go).
}

func hasDirectiveInHeaders(headers http.Header) bool {
	if headers == nil {
		return false
	}
	for _, keys := range directiveKeyRegistry {
		if keys.header != "" && headers.Get(keys.header) != "" {
			return true
		}
	}
	return false
}

func hasDirectiveInQueryParams(queryArgs url.Values) bool {
	if queryArgs == nil {
		return false
	}
	for _, keys := range directiveKeyRegistry {
		if keys.query != "" && queryArgs.Get(keys.query) != "" {
			return true
		}
	}
	return false
}

func (r *NormalizedRequest) isDirectiveAllowed(queryKey string) bool {
	if r.allowClientDirectiveMatcher == nil {
		return true
	}
	if queryKey == "" {
		return false
	}
	return r.allowClientDirectiveMatcher(queryKey)
}

func (r *NormalizedRequest) EnrichFromHttp(headers http.Header, queryArgs url.Values, mode UserAgentTrackingMode) {
	hasDirectives := hasDirectiveInHeaders(headers) || hasDirectiveInQueryParams(queryArgs)

	// Extract user agent (always needed)
	userAgent := r.getUserAgent(headers, queryArgs)
	if userAgent != "" {
		if mode == UserAgentTrackingModeRaw {
			r.agentName.Store(userAgent)
		} else {
			r.agentName.Store(r.simplifyAgentName(userAgent))
		}
	}

	if !hasDirectives {
		return
	}

	r.Lock()
	defer r.Unlock()

	// Copy-On-Write: If we have existing (likely shared) directives, clone them.
	// If nil, create new.
	if r.directives == nil {
		r.directives = &RequestDirectives{}
	} else {
		r.directives = r.directives.Clone()
	}

	// Headers have precedence over directive defaults, but should only override when explicitly provided.

	getHeader := func(key string) string {
		if hv := headers.Get(key); hv != "" && r.isDirectiveAllowed(headerToQueryKey[key]) {
			return hv
		}
		return ""
	}

	if hv := getHeader(headerDirectiveRetryEmpty); hv != "" {
		r.directives.RetryEmpty = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveRetryPending); hv != "" {
		r.directives.RetryPending = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveSkipCacheRead); hv != "" {
		r.directives.SkipCacheRead = strings.TrimSpace(hv)
	}
	if hv := getHeader(headerDirectiveUseUpstream); hv != "" {
		r.directives.UseUpstream = hv
	}
	if hv := getHeader(headerDirectiveSkipInterpolation); hv != "" {
		r.directives.SkipInterpolation = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveSkipConsensus); hv != "" {
		r.directives.SkipConsensus = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}

	// Validation Headers
	if hv := getHeader(headerDirectiveEnforceHighestBlock); hv != "" {
		r.directives.EnforceHighestBlock = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveEnforceGetLogsRange); hv != "" {
		r.directives.EnforceGetLogsBlockRange = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveEnforceNonNullTaggedBlocks); hv != "" {
		r.directives.EnforceNonNullTaggedBlocks = strings.ToLower(strings.TrimSpace(hv)) == "true"
	}
	if hv := getHeader(headerDirectiveIntegrity); hv != "" {
		r.directives.IntegritySelector = strings.TrimSpace(hv)
	}

	// Query parameters come after headers so they can still override when explicitly present in URL.

	getQueryArg := func(key string) string {
		if hv := queryArgs.Get(key); hv != "" && r.isDirectiveAllowed(key) {
			return hv
		}
		return ""
	}

	if hv := getQueryArg(queryDirectiveIntegrity); hv != "" {
		r.directives.IntegritySelector = strings.TrimSpace(hv)
	}
	if useUpstream := getQueryArg(queryDirectiveUseUpstream); useUpstream != "" {
		r.directives.UseUpstream = strings.TrimSpace(useUpstream)
	}

	if retryEmpty := getQueryArg(queryDirectiveRetryEmpty); retryEmpty != "" {
		r.directives.RetryEmpty = strings.ToLower(strings.TrimSpace(retryEmpty)) == "true"
	}

	if retryPending := getQueryArg(queryDirectiveRetryPending); retryPending != "" {
		r.directives.RetryPending = strings.ToLower(strings.TrimSpace(retryPending)) == "true"
	}

	if skipCacheRead := getQueryArg(queryDirectiveSkipCacheRead); skipCacheRead != "" {
		r.directives.SkipCacheRead = strings.TrimSpace(skipCacheRead)
	}

	if skipInterpolation := getQueryArg(queryDirectiveSkipInterpolation); skipInterpolation != "" {
		r.directives.SkipInterpolation = strings.ToLower(strings.TrimSpace(skipInterpolation)) == "true"
	}

	if skipConsensus := getQueryArg(queryDirectiveSkipConsensus); skipConsensus != "" {
		r.directives.SkipConsensus = strings.ToLower(strings.TrimSpace(skipConsensus)) == "true"
	}

	// Validation query parameters
	if v := getQueryArg(queryDirectiveEnforceHighestBlock); v != "" {
		r.directives.EnforceHighestBlock = strings.ToLower(strings.TrimSpace(v)) == "true"
	}
	if v := getQueryArg(queryDirectiveEnforceGetLogsRange); v != "" {
		r.directives.EnforceGetLogsBlockRange = strings.ToLower(strings.TrimSpace(v)) == "true"
	}
	if v := getQueryArg(queryDirectiveEnforceNonNullTaggedBlocks); v != "" {
		r.directives.EnforceNonNullTaggedBlocks = strings.ToLower(strings.TrimSpace(v)) == "true"
	}
}

// ShouldSkipCacheRead reports whether a cache read should be skipped for this request.
// The directive may be "true" (skip all connectors) or a pattern (e.g. "redis-*") to skip only matching connectors.
// connectorId is the cache connector being considered; pass "" when not evaluating a specific connector (e.g. before consulting any cache).
func (r *NormalizedRequest) ShouldSkipCacheRead(connectorId string) bool {
	if r == nil || r.directives == nil {
		return false
	}
	v := r.directives.SkipCacheRead
	if v == "" || strings.EqualFold(v, "false") {
		return false
	}
	if strings.EqualFold(v, "true") {
		return true
	}
	if connectorId == "" {
		return false
	}
	matched, _ := WildcardMatch(v, connectorId)
	return matched
}

func (r *NormalizedRequest) Directives() *RequestDirectives {
	if r == nil {
		return nil
	}

	return r.directives
}

func (r *NormalizedRequest) LockWithTrace(ctx context.Context) {
	_, span := StartDetailSpan(ctx, "Request.Lock")
	defer span.End()
	r.Lock()
}

func (r *NormalizedRequest) RLockWithTrace(ctx context.Context) {
	_, span := StartDetailSpan(ctx, "Request.RLock")
	defer span.End()
	r.RLock()
}

// resolveJsonRpc returns this request's parsed envelope, parsing the raw body
// on first call and caching the result for every later caller. It is the only
// place NormalizedRequest turns a body into a JsonRpcRequest, so the method
// erpc authenticates, rate-limits, and caches on is by construction the method
// it sends upstream.
//
// It leaves the raw body in place; JsonRpcRequest is the caller that decides
// the body is no longer needed.
func (r *NormalizedRequest) resolveJsonRpc(ctx ...context.Context) (*JsonRpcRequest, error) {
	// Fast path: every caller after the first reads the published envelope
	// without touching the lock.
	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		return jrq, nil
	}

	if len(ctx) > 0 {
		_, span := StartDetailSpan(ctx[0], "Request.ResolveJsonRpc")
		defer span.End()
	}

	r.parseMu.Lock()
	defer r.parseMu.Unlock()

	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		return jrq, nil
	}

	rpcReq := new(JsonRpcRequest)
	if err := SonicCfg.Unmarshal(r.body, rpcReq); err != nil {
		// An unrepresentable id is a well-formed body with an unacceptable
		// member, so it keeps its own code (-32600) instead of becoming a
		// parse error (-32700).
		if HasErrorCode(err, ErrCodeJsonRpcRequestInvalidId) {
			return nil, err
		}
		return nil, NewErrJsonRpcRequestUnmarshal(err, r.body)
	}

	if rpcReq.Method == "" {
		return nil, NewErrJsonRpcRequestUnresolvableMethod(rpcReq)
	}

	// Publish last: callers compare this pointer and mutate what it points at
	// (params rewrites, cache-hash memoization), so one request must hand out
	// one envelope.
	r.jsonRpcRequest.Store(rpcReq)

	return rpcReq, nil
}

// Extract and prepare the request for forwarding.
func (r *NormalizedRequest) JsonRpcRequest(ctx ...context.Context) (*JsonRpcRequest, error) {
	if r == nil {
		return nil, nil
	}

	rpcReq, err := r.resolveJsonRpc(ctx...)
	if err != nil {
		return nil, err
	}

	// Safe to drop the raw body after successful parse to reduce retention of
	// ReadAll buffers. Take parseMu so the release cannot land while another
	// goroutine is still parsing that same body, and CAS so fan-out callers
	// write it once rather than once per attempt.
	if r.bodyCleared.CompareAndSwap(false, true) {
		r.parseMu.Lock()
		r.body = nil
		r.parseMu.Unlock()
	}

	return rpcReq, nil
}

// Method returns the method erpc authenticates, rate-limits, routes, and meters
// on. It reads the shared envelope rather than peeking at the raw body, so it
// reports the same method the upstream is asked to run. The envelope is the
// only cache: a second copy on the request would be a plain field read and
// written by every hedge and consensus goroutine at once.
func (r *NormalizedRequest) Method() (string, error) {
	if r == nil {
		return "", nil
	}

	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		return jrq.Method, nil
	}

	if len(r.body) > 0 {
		// resolveJsonRpc rather than JsonRpcRequest: this runs before routing,
		// which still reads the raw body.
		jrq, err := r.resolveJsonRpc()
		if err != nil {
			return "", err
		}
		return jrq.Method, nil
	}

	return "", NewErrJsonRpcRequestUnresolvableMethod(r.body)
}

// NetworkIdHint returns the "networkId" member carried in the request body,
// which routes a request that gave no /<architecture>/<chainId> path segments.
// Empty when the body omitted it or could not be parsed — an unparseable body
// is reported by Validate, well before routing asks.
func (r *NormalizedRequest) NetworkIdHint() string {
	if r == nil {
		return ""
	}
	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		return jrq.NetworkIdHint()
	}
	if len(r.body) == 0 {
		return ""
	}
	jrq, err := r.resolveJsonRpc()
	if err != nil {
		return ""
	}
	return jrq.NetworkIdHint()
}

func (r *NormalizedRequest) Body() []byte {
	return r.body
}

func (r *NormalizedRequest) MarshalZerologObject(e *zerolog.Event) {
	if r == nil {
		return
	}

	if lu := r.lastUpstream.Load(); lu != nil {
		if lup := lu.(Upstream); lup != nil {
			if lup.Config() != nil {
				e.Str("lastUpstream", lup.Id())
			} else {
				e.Str("lastUpstream", fmt.Sprintf("%p", lup))
			}
		} else {
			e.Str("lastUpstream", "nil")
		}
	} else {
		e.Str("lastUpstream", "nil")
	}

	if r.network != nil {
		e.Str("networkId", r.network.Id())
	}

	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		e.Object("jsonRpc", jrq)
	} else if r.body != nil {
		if IsSemiValidJson(r.body) {
			e.RawJSON("body", r.body)
		} else {
			e.Str("body", string(r.body))
		}
	}
}

// SetClientIP stores the resolved client IP address
func (r *NormalizedRequest) SetClientIP(ip string) {
	if r == nil {
		return
	}
	r.clientIP.Store(ip)
}

// SetClientBatch records the client batch this request came in.
func (r *NormalizedRequest) SetClientBatch(b *ClientBatch) {
	if r == nil {
		return
	}
	r.clientBatch.Store(b)
}

// ClientBatch returns the client batch this request came in, or nil.
func (r *NormalizedRequest) ClientBatch() *ClientBatch {
	if r == nil {
		return nil
	}
	return r.clientBatch.Load()
}

// ClientIP returns the resolved client IP address or "n/a" if not available
func (r *NormalizedRequest) ClientIP() string {
	if r == nil {
		return "n/a"
	}
	if v := r.clientIP.Load(); v != nil {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return "n/a"
}

// Agent names of requests eRPC builds itself, so metrics tell them apart from
// client calls that send no User-Agent ("unknown").
const (
	AgentNameStatePoller  = "erpc/state-poller"
	AgentNameChainTracker = "erpc/chain-tracker"
	AgentNameIntegrity    = "erpc/integrity"
	AgentNameProbe        = "erpc/probe"
)

// SetAgentName stores the agent name directly without HTTP-specific parsing
func (r *NormalizedRequest) SetAgentName(name string) {
	if r == nil || name == "" {
		return
	}
	r.agentName.Store(name)
}

// TODO Move evm specific data to RequestMetadata struct so we can have multiple architectures besides evm
func (r *NormalizedRequest) EvmBlockRef() interface{} {
	if r == nil {
		return nil
	}
	return r.evmBlockRef.Load()
}

func (r *NormalizedRequest) SetEvmBlockRef(blockRef interface{}) {
	if r == nil || blockRef == nil {
		return
	}
	r.evmBlockRef.Store(blockRef)
}

func (r *NormalizedRequest) EvmBlockNumber() interface{} {
	if r == nil {
		return nil
	}
	return r.evmBlockNumber.Load()
}

func (r *NormalizedRequest) SetEvmBlockNumber(blockNumber interface{}) {
	if r == nil || blockNumber == nil {
		return
	}
	r.evmBlockNumber.Store(blockNumber)
}

func (r *NormalizedRequest) MarshalJSON() ([]byte, error) {
	if r.body != nil {
		return r.body, nil
	}

	if jrq := r.jsonRpcRequest.Load(); jrq != nil {
		return SonicCfg.Marshal(map[string]interface{}{
			"method": jrq.Method,
		})
	}

	if m, _ := r.Method(); m != "" {
		return SonicCfg.Marshal(map[string]interface{}{
			"method": m,
		})
	}

	return nil, nil
}

// SetEvmWirePinHeight records the explicit block height pinned onto the wire
// by evm.PinLatestTag for this request.
func (r *NormalizedRequest) SetEvmWirePinHeight(h int64) {
	if r == nil || h <= 0 {
		return
	}
	r.evmWirePinHeight.Store(h)
}

// EvmWirePinHeight returns the explicit block height pinned onto the wire by
// evm.PinLatestTag, or 0 if no wire pin was applied.
func (r *NormalizedRequest) EvmWirePinHeight() int64 {
	if r == nil {
		return 0
	}
	return r.evmWirePinHeight.Load()
}

// EvmHead is the Head r took, nil before it took one.
func (r *NormalizedRequest) EvmHead() *EvmHead {
	if r == nil {
		return nil
	}
	return r.evmHead.Load()
}

// TakeEvmHead makes h r's Head unless r took one already, and returns r's
// Head: concurrent first readers of one request all get the same value.
func (r *NormalizedRequest) TakeEvmHead(h *EvmHead) *EvmHead {
	if r.evmHead.CompareAndSwap(nil, h) {
		return h
	}
	return r.evmHead.Load()
}

// HeadRefusal is the refusal verdict r took, nil before it took one.
func (r *NormalizedRequest) HeadRefusal() *HeadRefusal {
	if r == nil {
		return nil
	}
	return r.headRefusal.Load()
}

// TakeHeadRefusal makes v r's verdict unless r took one already, and
// returns r's verdict.
func (r *NormalizedRequest) TakeHeadRefusal(v *HeadRefusal) *HeadRefusal {
	if r.headRefusal.CompareAndSwap(nil, v) {
		return v
	}
	return r.headRefusal.Load()
}

// EvmPinned is whether the lane's view pinned r's block when r first
// asked, by pinned; a nil r asks pinned each time. r's multiplexer key and
// its refusal verdict read this one answer, a follower's verdict taken
// after its leader's answer too: a pin while it waited never turns the
// null its side shares into missing data (spec §7).
func (r *NormalizedRequest) EvmPinned(pinned func() bool) bool {
	if r == nil {
		return pinned()
	}
	if v := r.evmPinned.Load(); v != 0 {
		return v == pinnedYes
	}
	v := pinnedNo
	if pinned() {
		v = pinnedYes
	}
	if r.evmPinned.CompareAndSwap(0, v) {
		return v == pinnedYes
	}
	return r.evmPinned.Load() == pinnedYes
}

// evmPinned values: 0 before r asked.
const (
	pinnedNo int32 = iota + 1
	pinnedYes
)

// TagStateSkips is r's tag-state decision: the upstream ids the gate skips,
// nil unless r is a family-3 request whose "latest" reaches upstreams as the
// tag (spec §6.11).
func (r *NormalizedRequest) TagStateSkips() map[string]bool {
	if r == nil {
		return nil
	}
	if m := r.tagStateSkips.Load(); m != nil {
		return *m
	}
	return nil
}

// TakeTagStateSkips makes skips r's tag-state decision unless r took one
// already, and returns r's decision: one per request, every attempt and
// hedge reads it.
func (r *NormalizedRequest) TakeTagStateSkips(skips map[string]bool) map[string]bool {
	if r.tagStateSkips.CompareAndSwap(nil, &skips) {
		return skips
	}
	return *r.tagStateSkips.Load()
}

func (r *NormalizedRequest) CacheHash(ctx ...context.Context) (string, error) {
	rq, err := r.JsonRpcRequest(ctx...)
	if err != nil {
		return "", err
	}

	if rq != nil {
		return rq.CacheHash(ctx...)
	}

	return "", fmt.Errorf("request is not valid to generate cache hash")
}

func (r *NormalizedRequest) Validate() error {
	if r == nil {
		return NewErrInvalidRequest(fmt.Errorf("request is nil"))
	}

	if r.body == nil && r.jsonRpcRequest.Load() == nil {
		return NewErrInvalidRequest(fmt.Errorf("request body is nil"))
	}

	method, err := r.Method()
	if err != nil {
		return NewErrInvalidRequest(err)
	}

	if method == "" {
		return NewErrInvalidRequest(fmt.Errorf("method is required"))
	}

	// JSON-RPC 2.0 §4: an id is a string, a number, or null. Answer any other
	// id as an Invalid Request here, before routing, so it reaches no
	// upstream instead of failing late on every one of them.
	if jrq, err := r.resolveJsonRpc(); err == nil && jrq != nil {
		jrq.RLock()
		invalid := jrq.idInvalid
		jrq.RUnlock()
		if invalid {
			return NewErrInvalidRequest(NewErrJsonRpcExceptionInternal(
				0,
				JsonRpcErrorClientSideException,
				"invalid request: id must be a string, number, or null",
				nil,
				nil,
			))
		}
	}

	return nil
}

// IsCompositeRequest returns whether this request is a top-level composite request
func (r *NormalizedRequest) IsCompositeRequest() bool {
	if r == nil {
		return false
	}
	return r.CompositeType() != CompositeTypeNone
}

func (r *NormalizedRequest) CompositeType() string {
	if r == nil {
		return ""
	}
	if ct := r.compositeType.Load(); ct != nil {
		return ct.(string)
	}
	return ""
}

func (r *NormalizedRequest) SetCompositeType(compositeType string) {
	if r == nil || compositeType == "" {
		return
	}
	r.compositeType.Store(compositeType)
}

func (r *NormalizedRequest) ParentRequestId() interface{} {
	if r == nil {
		return nil
	}
	return r.parentRequestId.Load()
}

func (r *NormalizedRequest) SetParentRequestId(parentId interface{}) {
	if r == nil || parentId == nil {
		return
	}
	r.parentRequestId.Store(parentId)
}

func (r *NormalizedRequest) SvmScanPageLimit() int64 {
	if r == nil {
		return 0
	}
	return r.svmScanPageLimit.Load()
}

func (r *NormalizedRequest) SetSvmScanPageLimit(limit int64) {
	if r == nil || limit < 0 {
		return
	}
	r.svmScanPageLimit.Store(limit)
}

func (r *NormalizedRequest) Finality(ctx context.Context) DataFinalityState {
	if r == nil {
		return DataFinalityStateUnknown
	}

	// Check if we have a cached value
	if f := r.finality.Load(); f != nil {
		return f.(DataFinalityState)
	}

	// Calculate and cache the finality
	if r.network != nil {
		finality := r.network.GetFinality(ctx, r, nil)
		// Only cache if we got a definitive answer (not unknown)
		if finality != DataFinalityStateUnknown {
			r.finality.Store(finality)
		}
		return finality
	}

	return DataFinalityStateUnknown
}

// CopyHttpContextFrom copies HTTP context (headers and query parameters) from another request
// This ensures user agent information is preserved for metrics when creating derived requests
func (r *NormalizedRequest) CopyHttpContextFrom(source *NormalizedRequest) {
	if r == nil || source == nil {
		return
	}

	r.Lock()
	defer r.Unlock()

	source.RLock()
	defer source.RUnlock()

	// Copy the user agent information
	if agentName := source.agentName.Load(); agentName != nil {
		r.agentName.Store(agentName)
	}

	// Also copy the user if it exists
	if user := source.User(); user != nil {
		r.SetUser(user)
	}

	// Preserve resolved client IP so derived/split sub-requests stay isolated
	// under per-IP rate-limit rules.
	if clientIP := source.clientIP.Load(); clientIP != nil {
		r.clientIP.Store(clientIP)
	}

	// Sub-requests share their parent's turn in split slots and its batch limits.
	if b := source.clientBatch.Load(); b != nil {
		r.clientBatch.Store(b)
	}

	// Carry the auth strategy stamp so a derived request (e.g. an
	// eth_getLogs split sub-request) selects the same consensus policy as its
	// parent instead of falling back to default (Copilot finding: derived
	// requests got a fresh exec state and lost the strategy name).
	if name, ok := source.ExecState().AuthStrategy(); ok {
		if p := source.ExecState().authStrategyPtr(); p != nil {
			r.ExecState().SetAuthStrategy(p)
		} else {
			r.ExecState().SetAuthStrategy(&name)
		}
	}
}

func (r *NormalizedRequest) SetUpstreams(upstreams []Upstream) {
	if r == nil {
		return
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	r.upstreamList = upstreams
	if r.ConsumedUpstreams == nil {
		r.ConsumedUpstreams = &sync.Map{}
	}
}

// SetNetworkUpstreams stores the network-registry upstream list for this
// request (cordon-inclusive, method-eligible). The consensus-policy selector
// uses it to observe punishment / operator cordons that selection already
// dropped from Upstreams(). Consensus reorder must not overwrite this list.
// An empty slice is a real snapshot (e.g. nothing method-eligible) and must
// not be treated as "never set".
func (r *NormalizedRequest) SetNetworkUpstreams(upstreams []Upstream) {
	if r == nil {
		return
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	r.networkUpstreamList = upstreams
	r.networkUpstreamsSet = true
}

// HasNetworkUpstreams reports whether SetNetworkUpstreams was called, even
// when the stored snapshot is empty. The selector falls back to Upstreams()
// only when this is false (unit tests / non-network paths).
func (r *NormalizedRequest) HasNetworkUpstreams() bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	return r.networkUpstreamsSet
}

// UpstreamsCount returns the number of available upstreams for this request
func (r *NormalizedRequest) UpstreamsCount() int {
	if r == nil {
		return 0
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	return len(r.upstreamList)
}

// Upstreams returns a snapshot copy of the ordered upstream list set for
// this request. Safe for concurrent use; mutating the returned slice does
// not affect the request (use SetUpstreams to install a new order).
func (r *NormalizedRequest) Upstreams() []Upstream {
	if r == nil {
		return nil
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	if len(r.upstreamList) == 0 {
		return nil
	}
	return slices.Clone(r.upstreamList)
}

// SelectableUpstreams returns a snapshot copy of the request's upstreams
// matching its UseUpstream selector, in selection order.
func (r *NormalizedRequest) SelectableUpstreams() []Upstream {
	if r == nil {
		return nil
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	if len(r.upstreamList) == 0 {
		return nil
	}
	if r.directives == nil || r.directives.UseUpstream == "" {
		return slices.Clone(r.upstreamList)
	}
	out := make([]Upstream, 0, len(r.upstreamList))
	for _, u := range r.upstreamList {
		if r.matchesUseUpstreamLocked(u) {
			out = append(out, u)
		}
	}
	return out
}

// MarkEscalatedToFallbacks reports true only for the first caller, so a
// request escalates to the fallback tier at most once.
func (r *NormalizedRequest) MarkEscalatedToFallbacks() bool {
	if r == nil {
		return false
	}
	return r.escalatedToFallbacks.CompareAndSwap(false, true)
}

// EscalatedToFallbacks reports whether this request has already escalated to
// the fallback tier.
func (r *NormalizedRequest) EscalatedToFallbacks() bool {
	if r == nil {
		return false
	}
	return r.escalatedToFallbacks.Load()
}

// NetworkUpstreams returns a snapshot of the network-registry list (cordon-
// inclusive, method-eligible) set via SetNetworkUpstreams. Returns nil when
// unset; returns an empty (non-nil) slice when set to empty so callers can
// distinguish "no registry snapshot" from "registry had zero eligible
// upstreams". Safe for concurrent use.
func (r *NormalizedRequest) NetworkUpstreams() []Upstream {
	if r == nil {
		return nil
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	if !r.networkUpstreamsSet {
		return nil
	}
	out := make([]Upstream, len(r.networkUpstreamList))
	copy(out, r.networkUpstreamList)
	return out
}

// UserId returns the user ID from the user object, or "n/a" if not available
func (r *NormalizedRequest) UserId() string {
	if r == nil {
		return "n/a"
	}

	user := r.User()
	if user != nil && user.Id != "" {
		return user.Id
	}

	return "n/a"
}

// AgentName returns the cached agent name. The agent name should be populated via EnrichFromHttp().
func (r *NormalizedRequest) AgentName() string {
	if r == nil {
		return "unknown"
	}

	// Check if cached agent name is available
	if cachedAgentName := r.agentName.Load(); cachedAgentName != nil {
		return cachedAgentName.(string)
	}

	// If not cached, return unknown (EnrichFromHttp should be called to populate this)
	return "unknown"
}

// getUserAgent returns the user agent string, with query parameter taking precedence over header
func (r *NormalizedRequest) getUserAgent(headers http.Header, queryArgs url.Values) string {
	// Query parameter takes precedence
	if queryArgs != nil {
		if userAgent := queryArgs.Get("user-agent"); userAgent != "" {
			return userAgent
		}
	}

	// Fallback to User-Agent header
	if headers != nil {
		return headers.Get("User-Agent")
	}

	return ""
}

// simplifyAgentName extracts and simplifies the agent name for low cardinality metrics
func (r *NormalizedRequest) simplifyAgentName(userAgent string) string {
	userAgent = strings.ToLower(strings.TrimSpace(userAgent))

	// Common patterns for agent name extraction
	if strings.Contains(userAgent, "curl") {
		return "curl"
	}
	if strings.Contains(userAgent, "wget") {
		return "wget"
	}
	if strings.Contains(userAgent, "postman") {
		return "postman"
	}
	if strings.Contains(userAgent, "insomnia") {
		return "insomnia"
	}
	if strings.Contains(userAgent, "httpie") {
		return "httpie"
	}
	if strings.Contains(userAgent, "python") {
		return "python"
	}
	if strings.Contains(userAgent, "node") || strings.Contains(userAgent, "javascript") {
		return "nodejs"
	}
	if strings.Contains(userAgent, "go-http-client") || strings.Contains(userAgent, "go/") {
		return "go"
	}
	if strings.Contains(userAgent, "java") {
		return "java"
	}
	if strings.Contains(userAgent, "rust") {
		return "rust"
	}
	if strings.Contains(userAgent, "ruby") {
		return "ruby"
	}
	if strings.Contains(userAgent, "php") {
		return "php"
	}
	if strings.Contains(userAgent, "chrome") {
		return "chrome"
	}
	if strings.Contains(userAgent, "firefox") {
		return "firefox"
	}
	if strings.Contains(userAgent, "safari") {
		return "safari"
	}
	if strings.Contains(userAgent, "edge") {
		return "edge"
	}
	if strings.Contains(userAgent, "viem") {
		return "viem"
	}
	if strings.Contains(userAgent, "ethers") {
		return "ethers"
	}
	if strings.Contains(userAgent, "web3") {
		return "web3"
	}
	if strings.Contains(userAgent, "alchemy") {
		return "alchemy-sdk"
	}
	if strings.Contains(userAgent, "infura") {
		return "infura-sdk"
	}
	if strings.Contains(userAgent, "quicknode") {
		return "quicknode-sdk"
	}

	// Try to extract first word before version or space
	parts := strings.Fields(userAgent)
	if len(parts) > 0 {
		name := parts[0]
		// Remove version info from the name part
		if idx := strings.IndexAny(name, "/()"); idx != -1 {
			name = name[:idx]
		}
		// Limit length to prevent high cardinality
		if len(name) > 20 {
			name = name[:20]
		}
		if name != "" {
			return name
		}
	}

	return "other"
}

func (r *NormalizedRequest) NextUpstream() (Upstream, error) {
	return r.NextUpstreamWhere(nil)
}

// NextUpstreamWhere selects and reserves the next available upstream for which
// allow returns true (or any upstream when allow is nil). When allow is nil,
// UpstreamIdx advances in normal round-robin order. When allow is non-nil (for
// example, a speculative hedge leg filtering out skipTags), selection scans
// from UpstreamIdx without advancing the shared cursor so primary/failover
// sweeps do not skip over filtered upstreams.
func (r *NormalizedRequest) NextUpstreamWhere(allow func(Upstream) bool) (Upstream, error) {
	if r == nil {
		return nil, fmt.Errorf("unexpected uninitialized request")
	}

	// Lock for 100% guaranteed sequential upstream selection
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	if len(r.upstreamList) == 0 {
		return nil, NewErrNoUpstreamsLeftToSelect(
			r,
			"no upstreams are set for this request",
		)
	}

	upstreamCount := len(r.upstreamList)

	if allow == nil {
		// Simple round-robin selection. The outer loop in networks.go is capped to prevent
		// infinite loops. Retryable errors are removed from ConsumedUpstreams by
		// MarkUpstreamCompleted, allowing re-selection on subsequent iterations.
		for range upstreamCount {
			idx := r.UpstreamIdx % uint32(upstreamCount)
			r.UpstreamIdx++ // Guaranteed increment for next caller

			if upstream := r.upstreamList[idx]; r.reserveLocked(upstream) {
				return upstream, nil
			}
		}
	} else {
		start := r.UpstreamIdx
		for off := 0; off < upstreamCount; off++ {
			idx := (start + uint32(off)) % uint32(upstreamCount)
			upstream := r.upstreamList[idx]
			if !allow(upstream) {
				continue
			}
			if r.reserveLocked(upstream) {
				return upstream, nil
			}
		}
	}

	return nil, NewErrNoUpstreamsLeftToSelect(
		r,
		"no more non-consumed or working upstreams left",
	)
}

// ReserveUpstream reserves upstream for an attempt when NextUpstream could
// select it: a caller with its own order (the refusal band's head-first
// retry) picks only what NextUpstream would.
func (r *NormalizedRequest) ReserveUpstream(upstream Upstream) bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	return r.reserveLocked(upstream)
}

// Reserved reports whether this request selected upstream and holds it: the
// attempt is in flight or answered for good. A cancelled or retryable miss
// releases it.
func (r *NormalizedRequest) Reserved(upstream Upstream) bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	if r.ConsumedUpstreams == nil {
		return false
	}
	_, ok := r.ConsumedUpstreams.Load(upstream)
	return ok
}

// Untried reports whether NextUpstream may still select upstream for a
// first answer: selectable, not consumed, and with no answer of it stored.
func (r *NormalizedRequest) Untried(upstream Upstream) bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	if !r.matchesUseUpstreamLocked(upstream) {
		return false
	}
	if _, tried := r.ErrorsByUpstream.Load(upstream); tried {
		return false
	}
	_, consumed := r.ConsumedUpstreams.Load(upstream)
	return !consumed
}

// MatchesUseUpstream reports whether the request's UseUpstream selector (a
// client's X-ERPC-Use-Upstream, or a split piece's pin) lets it select
// upstream at all, whatever it already tried; every upstream matches
// without one.
func (r *NormalizedRequest) MatchesUseUpstream(upstream Upstream) bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()
	return r.matchesUseUpstreamLocked(upstream)
}

// reserveLocked reserves upstream when it is selectable and not consumed
// (in flight, or completed this round).
func (r *NormalizedRequest) reserveLocked(upstream Upstream) bool {
	if !r.matchesUseUpstreamLocked(upstream) || r.failedPermanentlyLocked(upstream) {
		return false
	}
	_, loaded := r.ConsumedUpstreams.LoadOrStore(upstream, true)
	return !loaded
}

// matchesUseUpstreamLocked reports whether upstream matches the request's
// UseUpstream selector (its id or any of its tags, e.g.
// `use-upstream=family:systx`); every upstream does without one.
func (r *NormalizedRequest) matchesUseUpstreamLocked(upstream Upstream) bool {
	if r.directives == nil || r.directives.UseUpstream == "" {
		return true
	}
	match, err := UpstreamMatchesSelector(r.directives.UseUpstream, upstream)
	return err == nil && match
}

// failedPermanentlyLocked reports whether upstream already gave this request
// an answer no retry changes: an error not retryable toward it (method
// ignored, execution exception, etc.), a client-side exception (asking the
// same upstream again repeats the same rejection; only a different upstream
// can resolve a cross-client dialect difference), or a permanent missing-data
// verdict (a skipped slot, a history page that ends at its floor). Missing data
// is retryable toward other upstreams, but asking the same upstream again in a
// hedge leg or a retry repeats the same verdict. Other retryable errors,
// not-yet-available data included, leave it selectable.
func (r *NormalizedRequest) failedPermanentlyLocked(upstream Upstream) bool {
	prevErr, exists := r.ErrorsByUpstream.Load(upstream)
	if !exists {
		return false
	}
	pe, ok := prevErr.(error)
	return ok && (!IsRetryableTowardsUpstream(pe) ||
		HasErrorCode(pe, ErrCodeEndpointClientSideException) ||
		IsPermanentlyMissingData(pe))
}

// HasCorroboratedClientError reports whether at least two distinct upstreams
// have independently rejected this request with ErrEndpointClientSideException
// without opting into explicit compatibility failover
// (WithRetryableTowardNetwork(true), e.g. unsupported block tags or EIP-1898
// object selectors). Once two different upstreams agree the request is
// invalid, further retries and hedges only amplify load.
func (r *NormalizedRequest) HasCorroboratedClientError() bool {
	if r == nil {
		return false
	}
	count := 0
	r.ErrorsByUpstream.Range(func(_, value any) bool {
		err, ok := value.(error)
		if !ok || err == nil {
			return true
		}
		if HasErrorCode(err, ErrCodeEndpointClientSideException) && !IsExplicitlyRetryableTowardNetwork(err) {
			count++
			if count >= 2 {
				return false
			}
		}
		return true
	})
	return count >= 2
}

// AllUpstreamsFailedPermanently reports whether every upstream this request
// may select has already given an answer that NextUpstream will not re-select
// (an execution exception, an unsupported method, a permanent missing-data
// verdict). A retry or hedge can then draw no upstream at all, so it cannot
// change the outcome.
func (r *NormalizedRequest) AllUpstreamsFailedPermanently() bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	selectable := 0
	for _, upstream := range r.upstreamList {
		if !r.matchesUseUpstreamLocked(upstream) {
			continue
		}
		selectable++
		if !r.failedPermanentlyLocked(upstream) {
			return false
		}
	}
	return selectable > 0
}

// EveryUpstreamAnsweredEmpty reports whether every upstream this request
// may select answered empty or with an error no retry changes: a transient
// error (timeout, 429, 5xx) or an attempt still in flight in a sibling leg
// is no answer, and that upstream may hold what the rest lack. False with
// no selectable upstream.
func (r *NormalizedRequest) EveryUpstreamAnsweredEmpty() bool {
	if r == nil {
		return false
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	selectable := 0
	for _, upstream := range r.upstreamList {
		if !r.matchesUseUpstreamLocked(upstream) {
			continue
		}
		selectable++
		stored, ok := r.ErrorsByUpstream.Load(upstream)
		if !ok {
			return false
		}
		err, _ := stored.(error)
		if err == nil || !HasErrorCode(err, ErrCodeEndpointMissingData) && IsRetryableTowardsUpstream(err) {
			return false
		}
	}
	return selectable > 0
}

// MarkNullTxSettled marks this request's null transaction lookup as settled so
// hedge and retry wrappers stop without waiting for skipped duplicates or
// remaining unqueried upstreams.
func (r *NormalizedRequest) MarkNullTxSettled() {
	if r != nil {
		r.nullTxSettled.Store(true)
	}
}

// NullTxSettled reports whether nullSweep has already corroborated and settled
// a null transaction lookup for this request.
func (r *NormalizedRequest) NullTxSettled() bool {
	return r != nil && r.nullTxSettled.Load()
}

// EveryCanonicalUpstreamAnsweredEmpty reports whether every selectable upstream
// either answered empty/permanently itself or shares a canonical key (as
// produced by keyFn) with a selectable upstream that explicitly answered empty
// (ErrCodeEndpointMissingData). A transient error, an arbitrary non-retryable
// error (such as ErrEndpointUnsupported or ErrEndpointUnauthorized) on a twin,
// or an upstream still in flight on a distinct canonical endpoint does not
// cover unanswered twins.
func (r *NormalizedRequest) EveryCanonicalUpstreamAnsweredEmpty(keyFn func(Upstream) string) bool {
	if r == nil {
		return false
	}
	if keyFn == nil {
		return r.EveryUpstreamAnsweredEmpty()
	}
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	selectable := 0
	var emptyKeys map[string]struct{}
	var unanswered []Upstream
	for _, upstream := range r.upstreamList {
		if !r.matchesUseUpstreamLocked(upstream) {
			continue
		}
		selectable++
		stored, ok := r.ErrorsByUpstream.Load(upstream)
		if !ok {
			unanswered = append(unanswered, upstream)
			continue
		}
		err, _ := stored.(error)
		isEmpty := HasErrorCode(err, ErrCodeEndpointMissingData)
		if err == nil || (!isEmpty && IsRetryableTowardsUpstream(err)) {
			return false
		}
		if isEmpty {
			if emptyKeys == nil {
				emptyKeys = make(map[string]struct{})
			}
			emptyKeys[keyFn(upstream)] = struct{}{}
		}
	}
	if selectable == 0 {
		return false
	}
	for _, upstream := range unanswered {
		if _, covered := emptyKeys[keyFn(upstream)]; !covered {
			return false
		}
	}
	return true
}

func (r *NormalizedRequest) MarkUpstreamCompleted(ctx context.Context, upstream Upstream, resp *NormalizedResponse, err error) {
	r.upstreamMutex.Lock()
	defer r.upstreamMutex.Unlock()

	hasResponse := resp != nil && !resp.IsObjectNull(ctx)

	// Cancelled hedge — upstream wasn't really tried, just free reservation.
	if err != nil && HasErrorCode(err, ErrCodeEndpointRequestCanceled) {
		r.ConsumedUpstreams.Delete(upstream)
		return
	}

	// Store errors/non-present results for reporting (error messages, metrics).
	// Used by ErrUpstreamsExhausted, the "wrong empty" metric, EveryUpstreamAnsweredEmpty,
	// and error state labels. Also used as a within-round gate in NextUpstream for
	// permanent errors (method ignored, execution exception).
	//
	// Valid scalar zeros ("0x0", "0x", 0, false) classify as ResultPresent and
	// are NEVER recorded as synthetic ErrEndpointMissingData.
	presence := ResultAbsent
	if err == nil && resp != nil {
		presence = resp.ResultPresence(ctx)
	}
	if err != nil {
		r.ErrorsByUpstream.Store(upstream, err)
		r.headsAtError.Store(upstream, latestBlockOf(upstream))
	} else if resp != nil && presence != ResultPresent {
		jr, jrErr := resp.JsonRpcResponse(ctx)
		if jr == nil {
			r.ErrorsByUpstream.Store(upstream, NewErrEndpointMissingData(fmt.Errorf("upstream responded %s but cannot extract json-rpc response: %v", presence, jrErr), upstream))
		} else {
			r.ErrorsByUpstream.Store(upstream, NewErrEndpointMissingData(fmt.Errorf("upstream responded %s: %v", presence, jr.GetResultString()), upstream))
		}
		r.headsAtError.Store(upstream, latestBlockOf(upstream))
	}

	// Free from ConsumedUpstreams if the upstream can be retried on a
	// subsequent failsafe round:
	// - No response (pre-flight skip like block unavailable): retryable
	// - Error that's retryable toward the upstream: transient failure
	// - Absent / empty-set result: data may appear after emptyResultDelay
	// Permanent errors (method ignored, execution exception with response)
	// stay consumed. The ErrorsByUpstream gate in NextUpstream provides
	// additional within-round protection for those.
	isNonPresent := hasResponse && err == nil && presence != ResultPresent
	canReUse := !hasResponse || (err != nil && IsRetryableTowardsUpstream(err)) || isNonPresent
	if canReUse {
		r.ConsumedUpstreams.Delete(upstream)
	}
}

// HeadAtError returns the upstream's latest block as eRPC knew it when the
// upstream's ErrorsByUpstream entry was stored; 0 when unknown.
func (r *NormalizedRequest) HeadAtError(upstream Upstream) int64 {
	if v, ok := r.headsAtError.Load(upstream); ok {
		return v.(int64)
	}
	return 0
}

func latestBlockOf(upstream Upstream) int64 {
	eu, ok := upstream.(EvmUpstream)
	if !ok {
		return 0
	}
	sp := eu.EvmStatePoller()
	if sp == nil || sp.IsObjectNull() {
		return 0
	}
	return sp.LatestBlock()
}
