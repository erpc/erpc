package common

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

var _ EvmStatePoller = &FakeEvmStatePoller{}
var _ Upstream = &FakeUpstream{}
var _ EvmUpstream = &FakeUpstream{}
var _ HealthTracker = &FakeHealthTracker{}

type FakeUpstream struct {
	id                 string
	config             *UpstreamConfig
	network            Network
	networkIDOverride  string // set via WithFakeUpstreamNetworkID; "" → fall back to default
	evmStatePoller     EvmStatePoller
	cordoned           bool
	lastCordonedReason string
	cordonMu           sync.RWMutex
	tracker            HealthTracker
	stateProvenBlock   atomic.Int64
	forward            func(context.Context, *NormalizedRequest) (*NormalizedResponse, error)
}

func NewFakeUpstream(id string, opts ...func(*FakeUpstream)) Upstream {
	u := &FakeUpstream{
		id: id,
		config: &UpstreamConfig{
			Id: id,
		},
		tracker: &FakeHealthTracker{},
	}

	for _, opt := range opts {
		opt(u)
	}

	return u
}

func WithEvmStatePoller(evmStatePoller EvmStatePoller) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.evmStatePoller = evmStatePoller
	}
}

// WithTags sets the upstream's config tags (used by consensus
// requiredParticipants quotas, selection-policy tag filters, etc.).
func WithTags(tags ...string) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.config.Tags = tags
	}
}

// WithHealthTracker replaces the fake's HealthTracker. Used by consensus-
// policy selector tests that need CordonClasses to return a fixed set
// (FakeHealthTracker.CordonClasses is a no-op).
func WithHealthTracker(tr HealthTracker) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.tracker = tr
	}
}

// WithGrpcConfig sets the upstream's grpc config block (headers, etc.). Used by
// client tests that exercise grpc.headers handling.
func WithGrpcConfig(cfg *GrpcUpstreamConfig) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.config.Grpc = cfg
	}
}

// WithFakeUpstreamNetworkID overrides the network ID this fake reports.
// Tests that exercise per-network indexing (e.g.
// `tracker.GetUpstreamMetrics`'s `upstreamsByNetwork` lookup) need
// upstreams on DIFFERENT networks to validate the per-network scope.
// Default (no override) keeps the historical "evm:123" string so
// existing tests aren't affected.
func WithFakeUpstreamNetworkID(networkID string) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.networkIDOverride = networkID
	}
}

// WithForward makes Forward answer through fn; without it Forward returns
// nil, nil.
func WithForward(fn func(context.Context, *NormalizedRequest) (*NormalizedResponse, error)) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		u.forward = fn
	}
}

func (u *FakeUpstream) Id() string {
	return u.id
}

func (u *FakeUpstream) VendorName() string {
	return u.config.VendorName
}

func (u *FakeUpstream) Config() *UpstreamConfig {
	return u.config
}

func (u *FakeUpstream) IgnoreMethod(method string) {
	// No-op for testing
}

func (u *FakeUpstream) Logger() *zerolog.Logger {
	return &zerolog.Logger{}
}

func (u *FakeUpstream) EvmGetChainId(context.Context) (string, error) {
	return "123", nil
}

func (u *FakeUpstream) NetworkId() string {
	if u.networkIDOverride != "" {
		return u.networkIDOverride
	}
	return "evm:123"
}

func (u *FakeUpstream) NetworkLabel() string {
	if u.networkIDOverride != "" {
		return u.networkIDOverride
	}
	return "evm:123"
}

func (u *FakeUpstream) SetNetwork(network Network) {
	u.network = network
}

func (u *FakeUpstream) Network() Network {
	return u.network
}

func (u *FakeUpstream) EvmSyncingState() EvmSyncingState {
	return EvmSyncingStateUnknown
}

func (u *FakeUpstream) Vendor() Vendor {
	return nil
}

func (u *FakeUpstream) Tracker() HealthTracker {
	return u.tracker
}

func (u *FakeUpstream) SupportsNetwork(ctx context.Context, networkId string) (bool, error) {
	return true, nil
}

func (u *FakeUpstream) EvmIsBlockFinalized(ctx context.Context, blockNumber int64, forceFresh bool) (bool, error) {
	return false, nil
}

func (u *FakeUpstream) EvmStatePoller() EvmStatePoller {
	return u.evmStatePoller
}

func (u *FakeUpstream) Forward(ctx context.Context, nq *NormalizedRequest, skipSyncingCheck, isHedgeAttempt bool) (*NormalizedResponse, error) {
	if u.forward != nil {
		return u.forward(ctx, nq)
	}
	return nil, nil
}

func (u *FakeUpstream) Cordon(method string, reason string) {
	u.CordonClass(method, reason, CordonClassOperator)
}

func (u *FakeUpstream) CordonClass(method string, reason string, class CordonClass) {
	u.cordonMu.Lock()
	defer u.cordonMu.Unlock()
	u.cordoned = true
	u.lastCordonedReason = reason
}

// ShouldHandleMethod honors the upstream config's IgnoreMethods (glob patterns);
// everything else is handled. Mirrors the concrete upstream's default-allow
// behavior for tests.
func (u *FakeUpstream) ShouldHandleMethod(method string) (bool, error) {
	if u.config != nil {
		for _, ig := range u.config.IgnoreMethods {
			if m, err := WildcardMatch(ig, method); err == nil && m {
				return false, nil
			}
		}
	}
	return true, nil
}

func (u *FakeUpstream) Uncordon(method string, reason string) {
	u.UncordonClass(method, reason, CordonClassOperator)
}

func (u *FakeUpstream) UncordonClass(method string, reason string, class CordonClass) {
	u.cordonMu.Lock()
	defer u.cordonMu.Unlock()
	u.cordoned = false
	u.lastCordonedReason = ""
}

func (u *FakeUpstream) CordonedReason() (string, bool) {
	u.cordonMu.RLock()
	defer u.cordonMu.RUnlock()
	return u.lastCordonedReason, u.cordoned
}

func (u *FakeUpstream) EvmAssertBlockAvailability(ctx context.Context, forMethod string, confidence AvailbilityConfidence, forceFreshIfStale bool, blockNumber int64) (bool, error) {
	return true, nil
}

func (u *FakeUpstream) EvmStateProvenBlock() int64 { return u.stateProvenBlock.Load() }
func (u *FakeUpstream) EvmSetStateProvenBlock(n int64) {
	for {
		cur := u.stateProvenBlock.Load()
		if n <= cur || u.stateProvenBlock.CompareAndSwap(cur, n) {
			return
		}
	}
}

func (u *FakeUpstream) EvmEffectiveLatestBlock() int64 {
	if u.evmStatePoller == nil {
		return 0
	}
	return u.evmStatePoller.LatestBlock()
}

func (u *FakeUpstream) EvmEffectiveFinalizedBlock() int64 {
	if u.evmStatePoller == nil {
		return 0
	}
	return u.evmStatePoller.FinalizedBlock()
}

func (u *FakeUpstream) EvmBlockAvailabilityBounds() (int64, int64) {
	cfg := u.Config()
	if cfg == nil || cfg.Evm == nil || cfg.Evm.BlockAvailability == nil {
		return math.MinInt64, math.MaxInt64
	}
	minVal, maxVal := int64(math.MinInt64), int64(math.MaxInt64)
	minVal = fakeBoundValue(cfg.Evm.BlockAvailability.Lower, u.evmStatePoller, true)
	maxVal = fakeBoundValue(cfg.Evm.BlockAvailability.Upper, u.evmStatePoller, false)
	return minVal, maxVal
}

// fakeBoundValue mirrors the production ExactBlock / LatestBlockMinus shapes used
// by empty-outside-retention tests. Unresolvable latestBlockMinus (no poller /
// latest 0) stays unbounded so the waiver fail-closes.
func fakeBoundValue(bound *EvmAvailabilityBoundConfig, poller EvmStatePoller, isLower bool) int64 {
	unbounded := int64(math.MaxInt64)
	if isLower {
		unbounded = math.MinInt64
	}
	if bound == nil {
		return unbounded
	}
	if bound.ExactBlock != nil {
		return *bound.ExactBlock
	}
	if bound.LatestBlockMinus != nil {
		if poller == nil || poller.IsObjectNull() {
			return unbounded
		}
		latest := poller.LatestBlock()
		if latest <= 0 {
			return unbounded
		}
		return latest - *bound.LatestBlockMinus
	}
	return unbounded
}

// WithEvmBlockAvailability sets BlockAvailability on the fake (ExactBlock and/or
// LatestBlockMinus). Pair LatestBlockMinus with WithEvmStatePoller so lower
// bounds resolve the way production does.
func WithEvmBlockAvailability(ba *EvmBlockAvailabilityConfig) func(*FakeUpstream) {
	return func(u *FakeUpstream) {
		if u.config.Evm == nil {
			u.config.Evm = &EvmUpstreamConfig{}
		}
		u.config.Evm.BlockAvailability = ba
	}
}

type FakeEvmStatePoller struct {
	latestBlockNumber    int64
	finalizedBlockNumber int64
}

func NewFakeEvmStatePoller(latestBlockNumber int64, finalizedBlockNumber int64) EvmStatePoller {
	return &FakeEvmStatePoller{
		latestBlockNumber:    latestBlockNumber,
		finalizedBlockNumber: finalizedBlockNumber,
	}
}

func (p *FakeEvmStatePoller) EvmBlockNumber(ctx context.Context) (int64, error) {
	return p.latestBlockNumber, nil
}

func (p *FakeEvmStatePoller) Bootstrap(ctx context.Context) error {
	return nil
}

func (p *FakeEvmStatePoller) FinalizedBlock() int64 {
	return p.finalizedBlockNumber
}

func (p *FakeEvmStatePoller) EarliestBlock(probe EvmAvailabilityProbeType) int64 {
	return 0
}

func (p *FakeEvmStatePoller) PollEarliestBlockNumber(ctx context.Context, probe EvmAvailabilityProbeType, staleness time.Duration) (int64, error) {
	return 0, nil
}

func (p *FakeEvmStatePoller) IsBlockFinalized(blockNumber int64) (bool, error) {
	return blockNumber <= p.finalizedBlockNumber, nil
}

func (p *FakeEvmStatePoller) IsObjectNull() bool {
	return false
}

func (p *FakeEvmStatePoller) LatestBlock() int64 {
	return p.latestBlockNumber
}

// LatestReportAt has no receive time: a fake's report reaches no further
// than itself.
func (p *FakeEvmStatePoller) LatestReportAt() time.Time {
	return time.Time{}
}

// LatestAskAt is zero: a fake is never Asked.
func (p *FakeEvmStatePoller) LatestAskAt() time.Time {
	return time.Time{}
}

// NextPollAt is zero: a fake has no health poll.
func (p *FakeEvmStatePoller) NextPollAt() time.Time {
	return time.Time{}
}

// HeadBackingOff is false: a fake never fails a fetch.
func (p *FakeEvmStatePoller) HeadBackingOff() bool {
	return false
}

// CallGasCap is 0: a fake measures no gas cap.
func (p *FakeEvmStatePoller) CallGasCap() (uint64, bool) {
	return 0, false
}

func (p *FakeEvmStatePoller) Poll(ctx context.Context) error {
	return nil
}

func (p *FakeEvmStatePoller) PollFinalizedBlockNumber(ctx context.Context) (int64, error) {
	return p.finalizedBlockNumber, nil
}

func (p *FakeEvmStatePoller) PollLatestBlockNumber(ctx context.Context) (int64, error) {
	return p.latestBlockNumber, nil
}

func (p *FakeEvmStatePoller) SetNetworkConfig(config *NetworkConfig) {
	// No-op for testing
}

func (p *FakeEvmStatePoller) SetSyncingState(state EvmSyncingState) {
	// No-op for testing
}

func (p *FakeEvmStatePoller) SuggestFinalizedBlock(blockNumber int64, _ time.Time) {
	p.finalizedBlockNumber = blockNumber
}

func (p *FakeEvmStatePoller) SuggestLatestBlock(blockNumber int64, _ time.Time) {
	p.latestBlockNumber = blockNumber
}

func (p *FakeEvmStatePoller) RewindLatestBlock(blockNumber int64) {
	if blockNumber > 0 && blockNumber < p.latestBlockNumber {
		p.latestBlockNumber = blockNumber
	}
}

func (p *FakeEvmStatePoller) ObserveHead(n int64, _ time.Time) bool {
	if n > p.latestBlockNumber {
		p.latestBlockNumber = n
	}
	return true
}

func (p *FakeEvmStatePoller) Ask(context.Context, HeadNeed, time.Duration, time.Time, AskReason) HeadAnswer {
	return HeadAnswer{Outcome: AskSharedFresh, Block: p.latestBlockNumber}
}

func (p *FakeEvmStatePoller) AskBackground(HeadNeed, time.Duration, time.Time, AskReason) HeadAnswer {
	return HeadAnswer{Outcome: AskSharedFresh, Block: p.latestBlockNumber}
}

// ReadLatest takes no answer: the fake has no intake.
func (p *FakeEvmStatePoller) ReadLatest(time.Time) func([]byte, bool) EvmHeader {
	return func([]byte, bool) EvmHeader { return nil }
}

func (p *FakeEvmStatePoller) AskReaching(context.Context, int64, time.Duration, AskReason) HeadAnswer {
	return HeadAnswer{Outcome: AskSharedFresh, Block: p.latestBlockNumber}
}

func (p *FakeEvmStatePoller) RefreshFinalized(context.Context, time.Duration) bool { return true }
func (p *FakeEvmStatePoller) FinalizedReportAt() time.Time                         { return time.Time{} }

func (p *FakeEvmStatePoller) SyncingState() EvmSyncingState {
	return EvmSyncingStateUnknown
}

func (p *FakeEvmStatePoller) Wait() {}

func (p *FakeEvmStatePoller) GetDiagnostics() *EvmStatePollerDiagnostics {
	return &EvmStatePollerDiagnostics{
		Enabled:        true,
		LatestBlock:    p.latestBlockNumber,
		FinalizedBlock: p.finalizedBlockNumber,
		SyncingState:   EvmSyncingStateUnknown.String(),
	}
}

// FakeHealthTracker is a no-op implementation of HealthTracker for testing
type FakeHealthTracker struct {
	MisbehaviorRecorded     bool
	MisbehaviorCount        int
	LastMisbehaviorMethod   string
	LastMisbehaviorFinality DataFinalityState
	mu                      sync.Mutex
}

func (t *FakeHealthTracker) RecordUpstreamMisbehavior(up Upstream, method string, finality DataFinalityState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.MisbehaviorRecorded = true
	t.MisbehaviorCount++
	t.LastMisbehaviorMethod = method
	t.LastMisbehaviorFinality = finality
}

func (t *FakeHealthTracker) RecordUpstreamRequest(up Upstream, method string, finality DataFinalityState) {
	// No-op for testing
}

func (t *FakeHealthTracker) RecordUpstreamFailure(up Upstream, method string, finality DataFinalityState, err error) {
	// No-op for testing
}

func (t *FakeHealthTracker) Cordon(upstream Upstream, method string, reason string) {}

func (t *FakeHealthTracker) Uncordon(upstream Upstream, method string, reason string) {}

func (t *FakeHealthTracker) CordonClass(upstream Upstream, method string, reason string, class CordonClass) {
}

func (t *FakeHealthTracker) UncordonClass(upstream Upstream, method string, reason string, class CordonClass) {
}

func (t *FakeHealthTracker) CordonClasses(upstream Upstream, method string) []CordonClass {
	// No-op for testing
	return nil
}
