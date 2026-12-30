package common

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/util"
)

const (
	UpstreamTypeEvm UpstreamType = "evm"
)

// HeadNeed is what a head Ask must produce (spec §6.8); the Ask's pace
// is the oldest evidence that meets it.
type HeadNeed uint8

const (
	// HeadNeedNumber: a fresh number; a shared counter whose report is
	// younger than the pace meets it.
	HeadNeedNumber HeadNeed = iota
	// HeadNeedHash: a hash vote; only a local fetch sent within the pace
	// meets it.
	HeadNeedHash
	// HeadNeedFork: a hash need whose answer is fresh evidence of the
	// node's head, whatever its earlier votes say (spec §6.3 fork poll):
	// only a fork fetch meets it, sent after the Ask at pace 0, else
	// within the pace.
	HeadNeedFork
)

// AskReason is a head Ask's caller, the reason label of
// erpc_head_ask_total (spec §6.8, §17).
type AskReason string

const (
	// AskClock: a lane's block clock (spec §6.8); every such fetch is a
	// fire erpc_head_clock_total counts by kind.
	AskClock AskReason = "clock"
	// AskPoll: the latest part of an upstream's full poll, every
	// statePollerInterval; a head the upstream pushed or a clock fetch
	// within the interval meets it, within the interval plus a block, at
	// most two intervals, while the clock has a turn of the upstream
	// planned (ClockTurn).
	AskPoll    AskReason = "poll"
	AskRefusal AskReason = "refusal"
	AskSettle  AskReason = "settle"
)

// AskOutcome is how a head Ask was met, the outcome label of
// erpc_head_ask_total (spec §17).
type AskOutcome string

const (
	// AskFetched: the Ask started a fetch.
	AskFetched AskOutcome = "fetched"
	// AskSharedFresh: the shared counter met a number need.
	AskSharedFresh AskOutcome = "shared_fresh"
	// AskInflight: a local fetch sent within the pace met it, in flight
	// or answered.
	AskInflight AskOutcome = "inflight"
	// AskBackoff: the upstream backs off; nothing was fetched.
	AskBackoff AskOutcome = "backoff"
	// AskPushed: a head the upstream pushed within the pace met its
	// poll's latest part; nothing was fetched.
	AskPushed AskOutcome = "pushed"
)

// HeadAnswer is what a head Ask gives its caller: the fetch's one
// outcome, the same for every waiter.
type HeadAnswer struct {
	Outcome AskOutcome
	// Block is the upstream's latest counter after the outcome.
	Block int64
	// Header is the fetched latest header, parsed once at its fetch; nil
	// with no fetch answer.
	Header EvmHeader `tstype:"-"`
	// At is when the evidence that met the Ask was taken: the meeting
	// fetch's send, or the shared counter's report; zero with no evidence
	// (backoff, a fork fetch queued and not yet sent).
	At time.Time
	// Next is when an Ask at the same pace may fetch again: the meeting
	// fetch's send plus the pace or its backed-off cadence, the longer;
	// zero when it may now.
	Next time.Time
	Err  error `tstype:"-"`
}

// EvidenceAt is a voter's evidence time on an axis, latest or finalized
// (spec §6.8): the later of its newest report there and the send time of
// this instance's last Ask of it there. Every oldest-first ordering of
// voters reads it: a voter whose answers sit below its own counter never
// refreshes its report, and ordered by reports alone it would take every
// slot (§19 P1).
func EvidenceAt(report, asked time.Time) time.Time {
	if asked.After(report) {
		return asked
	}
	return report
}

// EvmHeader is a latest header past intake check 0, parsed once where it
// was fetched: the evm package's SourceHeader.
type EvmHeader interface {
	// Raw is the header as its upstream sent it.
	Raw() json.RawMessage
}

// EvmHeadReaches is the one head predicate (spec §6.4, #1099): u, with head
// as its latest, reaches block bn when head plus its
// headLagToleranceBlocks is at least bn. The availability gate's
// latestBlockMinus upper bounds and the ordering of upstreams by head read
// it.
func EvmHeadReaches(u Upstream, head, bn int64) bool {
	return head+EvmHeadLagTolerance(u) >= bn
}

// EvmHeadLagTolerance is u's headLagToleranceBlocks: how many blocks above
// its observed head u can serve.
func EvmHeadLagTolerance(u Upstream) int64 {
	if u == nil {
		return 0
	}
	if cfg := u.Config(); cfg != nil && cfg.Evm != nil {
		return cfg.Evm.HeadLagToleranceBlocks
	}
	return 0
}

type EvmUpstream interface {
	Upstream
	EvmGetChainId(ctx context.Context) (string, error)
	EvmIsBlockFinalized(ctx context.Context, blockNumber int64, forceFreshIfStale bool) (bool, error)
	EvmAssertBlockAvailability(ctx context.Context, forMethod string, confidence AvailbilityConfidence, forceFreshIfStale bool, blockNumber int64) (bool, error)
	EvmSyncingState() EvmSyncingState
	EvmStatePoller() EvmStatePoller
	// EvmEffectiveLatestBlock returns the latest block adjusted for the upstream's upper availability bound.
	// If the upstream has a blockAvailability.upper config (e.g., latestBlockMinus: 5), this returns
	// min(latestBlock, upperBound) instead of the raw latest block.
	EvmEffectiveLatestBlock() int64
	// EvmEffectiveFinalizedBlock returns the finalized block adjusted for the upstream's upper availability bound.
	// If the upstream has a blockAvailability.upper config, this returns min(finalizedBlock, upperBound).
	EvmEffectiveFinalizedBlock() int64
	// EvmBlockAvailabilityBounds returns the resolved [min, max] block range this upstream
	// is configured to serve. Returns (math.MinInt64, math.MaxInt64) for unbounded sides.
	EvmBlockAvailabilityBounds() (int64, int64)
}

// EvmStateProvenWriter is the OPTIONAL, separately-asserted surface the
// integrity state prober records proofs through. The proven head is telemetry
// (the state-proven block / proven-lag gauges), never a routing input.
// Deliberately NOT part of EvmUpstream: that interface is implemented outside
// this repo, and widening it broke every existing implementor — the chainId
// suggest-gate silently degraded when its upstream stopped satisfying the
// assertion. Optional capabilities are asserted narrowly, never added to the
// core interface.
type EvmStateProvenWriter interface {
	// EvmSetStateProvenBlock records a successful state proof at a height.
	// Monotonic: a lower value than the current one is ignored.
	EvmSetStateProvenBlock(int64)
}

type AvailbilityConfidence int

const (
	AvailbilityConfidenceBlockHead AvailbilityConfidence = 1
	AvailbilityConfidenceFinalized AvailbilityConfidence = 2
	// NOTE: there is deliberately no "state-proven" confidence. The proven head
	// (see the integrity state prober) advances at probe cadence, so on any
	// chain whose block time is shorter than that cadence it sits structurally
	// behind every honest upstream's claimed head — a routing bound built on it
	// would refuse the entire network's tip traffic. Absence of proof is not
	// evidence; only DISPROOF is, and the prober publishes that as upstream
	// misbehavior on the health tracker for selection policies to act on
	// (misbehaviorRateAbove), not as an availability confidence.
)

func (c AvailbilityConfidence) String() string {
	switch c {
	case AvailbilityConfidenceBlockHead:
		return "blockHead"
	case AvailbilityConfidenceFinalized:
		return "finalizedBlock"
	default:
		return fmt.Sprintf("unknown(%d)", c)
	}
}

func (c AvailbilityConfidence) MarshalYAML() (interface{}, error) {
	return c.String(), nil
}

func (c AvailbilityConfidence) MarshalJSON() ([]byte, error) {
	return SonicCfg.Marshal(c.String())
}

func (c *AvailbilityConfidence) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}

	switch strings.ToLower(s) {
	case "blockhead", "1":
		*c = AvailbilityConfidenceBlockHead
		return nil
	case "finalizedblock", "2":
		*c = AvailbilityConfidenceFinalized
		return nil
	}

	return fmt.Errorf("invalid availability confidence: %s", s)
}

type EvmNodeType string

const (
	EvmNodeTypeUnknown EvmNodeType = "unknown"
	EvmNodeTypeFull    EvmNodeType = "full"
	EvmNodeTypeArchive EvmNodeType = "archive"
)

type EvmSyncingState int

const (
	EvmSyncingStateUnknown EvmSyncingState = iota
	EvmSyncingStateSyncing
	EvmSyncingStateNotSyncing
)

func (s EvmSyncingState) String() string {
	switch s {
	case EvmSyncingStateSyncing:
		return "syncing"
	case EvmSyncingStateNotSyncing:
		return "not_syncing"
	default:
		return fmt.Sprintf("unknown(%d)", s)
	}
}

type EvmStatePoller interface {
	Bootstrap(ctx context.Context) error
	Poll(ctx context.Context) error
	// PollLatestBlockNumber is the latest block number after an Ask with a
	// number need; the error is the Ask's.
	PollLatestBlockNumber(ctx context.Context) (int64, error)
	PollFinalizedBlockNumber(ctx context.Context) (int64, error)
	PollEarliestBlockNumber(ctx context.Context, probe EvmAvailabilityProbeType, staleness time.Duration) (int64, error)
	SyncingState() EvmSyncingState
	SetSyncingState(state EvmSyncingState)
	LatestBlock() int64
	// LatestReportAt is when the latest block report's evidence was taken:
	// a poll's send time, else this instance's receive time.
	LatestReportAt() time.Time
	// FinalizedBlock is the upstream's finalized tag; only an upstream known
	// to have no finalized tag reports latest − the derived finality depth (#1079).
	FinalizedBlock() int64
	// FinalizedReportAt is LatestReportAt for the finalized block.
	FinalizedReportAt() time.Time
	// LatestAskAt is the send time of this instance's last Ask fetch of
	// latest, zero before any: the Ask half of EvidenceAt.
	LatestAskAt() time.Time
	// ClockTurn tells the upstream's full poll that its lane's block
	// clock planned a turn of it by by (spec §6.8): till then a full
	// poll's latest part is met by a local fetch sent within its interval
	// plus a block, at most two intervals.
	ClockTurn(by time.Time)
	// HeadBackingOff reports whether the upstream's head fetches back off
	// after node failures in a row, or answers in a row that brought a
	// benched upstream no new head: an Ask now fetches nothing.
	HeadBackingOff() bool
	// CallGasCap is the most gas the upstream lets one eth_call use, as
	// measured; 0 while unknown. measuring is true until the first probe
	// ends: the cap may then be any value.
	CallGasCap() (gasCap uint64, measuring bool)
	IsBlockFinalized(blockNumber int64) (bool, error)
	SuggestFinalizedBlock(blockNumber int64, at time.Time)
	// SuggestLatestBlock reports blockNumber, its evidence taken at at: an
	// answer's request send time, a push's receive time (spec §6.4).
	SuggestLatestBlock(blockNumber int64, at time.Time)
	// RewindLatestBlock writes blockNumber, a height the upstream's own
	// hash vote holds on the chain tracker's new branch, to the latest
	// counter when the counter is above it (spec §14 rollback write).
	RewindLatestBlock(blockNumber int64)
	// ObserveHead runs a source header's height, parsed once by intake,
	// through the upstream's part of intake: the chain-identity gate and
	// the head counter, as SuggestLatestBlock does. accepted: the counter
	// holds that height now.
	ObserveHead(number int64, at time.Time) (accepted bool)
	// Ask is the upstream's head Ask (spec §6.8): single-flight, its
	// outcome to every waiter; it waits for the answer or ctx's end. pace
	// is the oldest evidence the caller accepts, never below the cadence
	// (0 is the cadence; a fork need's pace is as given): callers keep no
	// fetch pacer of their own. A caller that Asks again passes as after
	// the At of the answer it last took from this upstream: evidence taken
	// at or before it never meets the Ask; zero for any.
	Ask(ctx context.Context, need HeadNeed, pace time.Duration, after time.Time, reason AskReason) HeadAnswer
	// AskReaching is a number-need Ask at pace for a caller that needs
	// block: a joined fetch that answers below it is followed by one fork
	// Ask; at most W in all.
	AskReaching(ctx context.Context, block int64, pace time.Duration, reason AskReason) HeadAnswer
	// AskBackground is Ask without waiting for the answer: the answer's
	// Outcome, Block, Next and At, no header.
	AskBackground(need HeadNeed, pace time.Duration, after time.Time, reason AskReason) HeadAnswer
	// ReadLatest takes a client's read of latest sent to the upstream as
	// the tag at sent (spec §6.4 client read): while it is out it is the
	// upstream's head fetch, which an Ask joins, unless another fetch was
	// out first. end takes its answer, the block (full: with its
	// transactions), or nil when it brought none, to intake as the
	// upstream's poll of latest, and returns the header when it passed
	// intake's checks, else nil.
	ReadLatest(sent time.Time) (end func(block []byte, full bool) EvmHeader)
	// RefreshFinalized polls the finalized block when the stored one was
	// reported more than maxAge ago (0: the poll cadence), or joins the
	// poll in flight, and waits for it until ctx ends. fetched is false
	// when the stored one is fresh, a refresh ended within maxAge, or the
	// upstream's finalized tag is given up.
	RefreshFinalized(ctx context.Context, maxAge time.Duration) (fetched bool)
	SetNetworkConfig(cfg *NetworkConfig)
	IsObjectNull() bool
	EarliestBlock(probe EvmAvailabilityProbeType) int64
	GetDiagnostics() *EvmStatePollerDiagnostics
	// Wait waits, once the app ctx ended, until no goroutine of the poller
	// runs; none starts after.
	Wait()
}

// EvmStatePollerDiagnostics contains diagnostic information about the state poller
// including block bounds, probe status, and any detection issues.
type EvmStatePollerDiagnostics struct {
	Enabled bool `json:"enabled"`

	// Block head information
	LatestBlock    int64 `json:"latestBlock"`
	FinalizedBlock int64 `json:"finalizedBlock"`

	// Syncing state
	SyncingState      string `json:"syncingState"`
	SkipSyncingCheck  bool   `json:"skipSyncingCheck,omitempty"`
	SyncingCheckError string `json:"syncingCheckError,omitempty"`

	// Latest block detection status
	SkipLatestBlockCheck      bool   `json:"skipLatestBlockCheck,omitempty"`
	LatestBlockFailureCount   int    `json:"latestBlockFailureCount,omitempty"`
	LatestBlockSuccessfulOnce bool   `json:"latestBlockSuccessfulOnce,omitempty"`
	LatestBlockDetectionIssue string `json:"latestBlockDetectionIssue,omitempty"`

	// Finalized block detection status
	SkipFinalizedCheck           bool   `json:"skipFinalizedCheck,omitempty"`
	FinalizedBlockFailureCount   int    `json:"finalizedBlockFailureCount,omitempty"`
	FinalizedBlockSuccessfulOnce bool   `json:"finalizedBlockSuccessfulOnce,omitempty"`
	FinalizedBlockDetectionIssue string `json:"finalizedBlockDetectionIssue,omitempty"`

	// Earliest block bounds per probe type
	EarliestByProbe map[EvmAvailabilityProbeType]*EvmProbeEarliestInfo `json:"earliestByProbe,omitempty"`
}

// EvmProbeEarliestInfo contains information about earliest block detection for a specific probe type
type EvmProbeEarliestInfo struct {
	ProbeType        EvmAvailabilityProbeType `json:"probeType"`
	EarliestBlock    int64                    `json:"earliestBlock"`
	SchedulerRunning bool                     `json:"schedulerRunning,omitempty"`
}

// ParseEvmBlockParam splits a JSON-RPC block parameter into a reference and a
// number: a hash or tag gives (ref, 0), a number gives (decimal ref, number).
// Block 0 gives ("", 0).
func ParseEvmBlockParam(param interface{}) (string, int64, error) {
	blockNumberStr, blockHash, err := util.ParseBlockParameter(param)
	if err != nil {
		return "", 0, err
	}
	if blockHash != nil {
		return fmt.Sprintf("0x%x", blockHash), 0, nil
	}
	if blockNumberStr == "" {
		return "", 0, nil
	}
	if !strings.HasPrefix(blockNumberStr, "0x") {
		return blockNumberStr, 0, nil
	}
	bn, err := HexToInt64(blockNumberStr)
	if err != nil {
		return "", 0, err
	}
	if bn > 0 {
		return strconv.FormatInt(bn, 10), bn, nil
	}
	return "", 0, nil
}

// EvmRequestedBlockNumber returns the highest block number the request's own
// parameters name, read through the method's reqRefs. ok is false when the
// method takes no block parameter, or when any parameter is a tag, a hash, or
// an omitted range bound: JSON-RPC reads an omitted fromBlock/toBlock as
// "latest".
func EvmRequestedBlockNumber(ctx context.Context, req *NormalizedRequest) (int64, bool) {
	method, err := req.Method()
	if err != nil {
		return 0, false
	}
	mc := ResolveMethodConfig(method, req.Network())
	if mc == nil || mc.Finalized || mc.Realtime || len(mc.ReqRefs) == 0 {
		return 0, false
	}
	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil {
		return 0, false
	}
	jrq.RLock()
	defer jrq.RUnlock()

	var highest int64
	found := false
	for _, ref := range mc.ReqRefs {
		val, err := jrq.PeekByPath(ref...)
		if err != nil {
			if omittedRangeBound(jrq, ref) {
				return 0, false
			}
			continue
		}
		blockRef, bn, err := ParseEvmBlockParam(val)
		if err != nil || (bn == 0 && blockRef != "") {
			return 0, false
		}
		if !found || bn > highest {
			highest = bn
		}
		found = true
	}
	return highest, found
}

func omittedRangeBound(jrq *JsonRpcRequest, ref []interface{}) bool {
	if len(ref) < 2 {
		return false
	}
	key, _ := ref[len(ref)-1].(string)
	if key != "fromBlock" && key != "toBlock" {
		return false
	}
	parent, err := jrq.PeekByPath(ref[:len(ref)-1]...)
	if err != nil {
		return false
	}
	_, isObject := parent.(map[string]interface{})
	return isObject
}

// EvmWireBlockTag returns the canonical lowercase EVM block tag ("latest",
// "finalized", "safe", "pending", "earliest") present in the request's
// effective wire parameters (after tag interpolation and any per-attempt
// WithWireParams override). It returns "" when the wire parameters name only
// concrete block numbers or hashes, carry no block selector, or mix two
// distinct tags (where a refusal cannot be attributed to one tag).
func EvmWireBlockTag(ctx context.Context, req *NormalizedRequest) string {
	if req == nil {
		return ""
	}
	return evmWireBlockTag(ctx, req, req.Network())
}

// EvmWireBlockTagDefault is EvmWireBlockTag resolved against built-in default
// method definitions without consulting req.Network().Config().
func EvmWireBlockTagDefault(ctx context.Context, req *NormalizedRequest) string {
	return evmWireBlockTag(ctx, req, nil)
}

func evmWireBlockTag(ctx context.Context, req *NormalizedRequest, network Network) string {
	if req == nil {
		return ""
	}
	method, err := req.Method()
	if err != nil || method == "" {
		return ""
	}
	mc := ResolveMethodConfig(method, network)
	if mc == nil || mc.Finalized || mc.Realtime || len(mc.ReqRefs) == 0 {
		return ""
	}
	if len(mc.ReqRefs) == 1 && len(mc.ReqRefs[0]) == 1 && mc.ReqRefs[0][0] == "*" {
		return ""
	}
	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return ""
	}
	jrq.RLock()
	params := WireParams(ctx, req, jrq.Params)
	var tag string
	for _, ref := range mc.ReqRefs {
		val, perr := peekParamsByPath(params, ref...)
		if perr != nil {
			continue
		}
		blockRef, bn, perr := ParseEvmBlockParam(val)
		if perr != nil || bn > 0 || blockRef == "" {
			continue
		}
		t := canonicalEvmBlockTag(blockRef)
		if t == "" {
			continue
		}
		if tag != "" && tag != t {
			jrq.RUnlock()
			return ""
		}
		tag = t
	}
	jrq.RUnlock()
	return tag
}

func canonicalEvmBlockTag(ref string) string {
	switch strings.ToLower(strings.TrimSpace(ref)) {
	case "latest":
		return "latest"
	case "finalized":
		return "finalized"
	case "safe":
		return "safe"
	case "pending":
		return "pending"
	case "earliest":
		return "earliest"
	default:
		return ""
	}
}
