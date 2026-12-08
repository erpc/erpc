package erpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	virtualFilterKindLogs   = "logs"
	virtualFilterKindBlocks = "blocks"

	virtualFilterSchemaVersion       = 1
	maxVirtualFilterHistory          = 64
	maxVirtualFilterRetainedLogBytes = 256 * 1024
	virtualFilterLockTtl             = 30 * time.Second
	virtualFilterLockWait            = 2 * time.Second
)

var (
	// errVirtualFilterHistoryLost is returned when a chain reorg crosses the
	// retained checkpoint history / reorgWindow so complete retractions cannot
	// be guaranteed; callers invalidate the filter with ErrFilterNotFound.
	errVirtualFilterHistoryLost = errors.New("virtual filter reorg exceeded retained checkpoint history")

	// errVirtualFilterBranchMismatch is returned when an unfinalized eth_getLogs
	// read cannot be proved consistent with the canonical branch hash committed
	// for the cursor (e.g. a reorg happened mid-poll or a node served an orphan branch).
	errVirtualFilterBranchMismatch = errors.New("virtual filter unfinalized log read mismatched canonical branch; retry poll")
)

// Outcome labels for MetricNetworkEvmVirtualFilterRequestsTotal.
const (
	vfOutcomeCreated       = "created"
	vfOutcomeEmptyPoll     = "empty_poll"
	vfOutcomeCacheHit      = "cache_hit"
	vfOutcomeUpstreamHit   = "upstream_hit"
	vfOutcomeReorgReplay   = "reorg_replay"
	vfOutcomeNotFound      = "not_found"
	vfOutcomeUninstalled   = "uninstalled"
	vfOutcomeInvalidParams = "invalid_params"
	vfOutcomeUnsupported   = "unsupported"
	vfOutcomeError         = "error"
)

type virtualFilterCheckpoint struct {
	Number int64  `json:"n"`
	Hash   string `json:"h"`
}

// virtualFilterDeliveredBlock retains logs delivered from an unfinalized block
// so a subsequent chain reorg can emit `removed: true` retractions before new
// canonical logs (matching go-ethereum eth_getFilterChanges semantics).
type virtualFilterDeliveredBlock struct {
	Number int64             `json:"n"`
	Hash   string            `json:"h,omitempty"`
	Logs   []json.RawMessage `json:"l"`
}

type virtualFilterState struct {
	Version  int    `json:"v"`
	Revision uint64 `json:"rev,omitempty"`
	CommitId string `json:"cid,omitempty"`
	Kind     string `json:"k"`
	UserId   string `json:"u,omitempty"`

	// Stored eth_newFilter criteria (reused for eth_getFilterChanges and eth_getFilterLogs).
	Address   json.RawMessage `json:"a,omitempty"`
	Topics    json.RawMessage `json:"t,omitempty"`
	FromBlock string          `json:"fb,omitempty"`
	ToBlock   string          `json:"tb,omitempty"`

	// Concrete lower/upper block bounds when eth_newFilter named numeric blocks or "earliest".
	FromBlockFloor *int64 `json:"fl,omitempty"`
	ToBlockLimit   *int64 `json:"tl,omitempty"`
	// FirstDelivered is the lowest block number this filter has ever scanned or
	// delivered to the caller (nil before any block has been delivered). Used to
	// distinguish pre-delivery creation-tip reorgs from post-delivery reorgs.
	FirstDelivered *int64 `json:"fd,omitempty"`

	// CursorBlock is the highest block already delivered (-1 before block 0).
	CursorBlock int64 `json:"cb"`
	// CursorHash is the canonical block hash of the highest real unfinalized
	// block checkpoint (lowercase 0x hex), empty before the first block or once
	// finalized. When a poll ends on a confirmed chain gap (e.g. a Filecoin
	// null round), CursorHashBlock records the real block height that
	// CursorHash belongs to while CursorBlock records the scanned height.
	CursorHash      string `json:"ch,omitempty"`
	CursorHashBlock *int64 `json:"chb,omitempty"`
	// ScannedNullRounds records confirmed permanent gap heights (e.g. Filecoin
	// null rounds) scanned past while unfinalized without a subsequent real
	// block checkpoint, independent of whether CursorHash is set. Re-checked
	// on subsequent polls so a reorg that fills a gap epoch is never skipped.
	ScannedNullRounds []int64 `json:"snr,omitempty"`
	// History holds recent (Number, Hash) pairs (ascending) for common-ancestor
	// walkback when the tip reorganizes.
	History []virtualFilterCheckpoint `json:"hi,omitempty"`

	// Delivered holds logs delivered for unfinalized blocks so reorgs can emit
	// `removed: true` retractions. Pruned past finalizedBlock and bounded by
	// maxVirtualFilterRetainedLogBytes; TruncatedUpTo records the highest block
	// whose delivered logs were dropped due to the byte budget.
	Delivered     []virtualFilterDeliveredBlock `json:"dl,omitempty"`
	TruncatedUpTo int64                         `json:"tu,omitempty"`
	// ReorgReplayUntil records the finalized upper height of an in-progress
	// reorg replay that could not finish in one poll (e.g. retractions-only
	// split, response-byte cap, or maxBlockSpan), keeping subsequent polls in
	// hash-bound replay mode so stale numbered caches cannot serve old-branch
	// data for finalized replacement heights.
	ReorgReplayUntil int64 `json:"rru,omitempty"`

	TouchedAtMs int64 `json:"ts"`
}

func (s *virtualFilterState) cursorHashBlock() int64 {
	if s == nil {
		return -1
	}
	if s.CursorHashBlock != nil {
		return *s.CursorHashBlock
	}
	return s.CursorBlock
}

// canonicalVirtualFilterMethod returns the canonical EVM filter method name
// (matched case-insensitively), or "" for any other method.
func canonicalVirtualFilterMethod(method string) string {
	switch strings.ToLower(method) {
	case "eth_newfilter":
		return "eth_newFilter"
	case "eth_newblockfilter":
		return "eth_newBlockFilter"
	case "eth_newpendingtransactionfilter":
		return "eth_newPendingTransactionFilter"
	case "eth_getfilterchanges":
		return "eth_getFilterChanges"
	case "eth_getfilterlogs":
		return "eth_getFilterLogs"
	case "eth_uninstallfilter":
		return "eth_uninstallFilter"
	default:
		return ""
	}
}

type vfReadScopeKey struct{}

type vfReadScope struct {
	useUpstream    string
	skipCacheRead  bool
	evmBlockNumber int64
}

func withVirtualFilterReadScope(ctx context.Context, sc vfReadScope) context.Context {
	return context.WithValue(ctx, vfReadScopeKey{}, sc)
}

func virtualFilterReadScopeFromContext(ctx context.Context) (vfReadScope, bool) {
	if ctx == nil {
		return vfReadScope{}, false
	}
	sc, ok := ctx.Value(vfReadScopeKey{}).(vfReadScope)
	return sc, ok
}

func vfEffectiveSelector(ctx context.Context, req *common.NormalizedRequest) string {
	if sc, ok := virtualFilterReadScopeFromContext(ctx); ok && sc.useUpstream != "" {
		return sc.useUpstream
	}
	if req != nil {
		return selectorOf(req)
	}
	return ""
}

func vfForceSkipCache(ctx context.Context) bool {
	sc, ok := virtualFilterReadScopeFromContext(ctx)
	return ok && sc.skipCacheRead
}

func (n *Network) safeBlockSourceSelector() string {
	if n != nil && n.cfg != nil && n.cfg.Evm != nil {
		return strings.TrimSpace(n.cfg.Evm.SafeBlockSource)
	}
	return ""
}

func (n *Network) applyVirtualFilterSafeScope(ctx context.Context, state *virtualFilterState) context.Context {
	if state == nil {
		return ctx
	}
	safeSrc := n.safeBlockSourceSelector()
	if safeSrc == "" {
		return ctx
	}
	if strings.EqualFold(state.ToBlock, "safe") || strings.EqualFold(state.FromBlock, "safe") {
		return withVirtualFilterReadScope(ctx, vfReadScope{useUpstream: safeSrc, skipCacheRead: true})
	}
	return ctx
}

// isVirtualFilterMethod reports whether method is intercepted by eRPC-managed
// virtual filters on this network (used to exclude virtual filter methods from
// shadow dispatch).
func (n *Network) isVirtualFilterMethod(method string) bool {
	return n != nil && n.cfg != nil && n.cfg.Architecture == common.ArchitectureEvm && n.virtualFiltersEnabled() && canonicalVirtualFilterMethod(method) != ""
}

func (n *Network) virtualFiltersConfig() *common.EvmVirtualFiltersConfig {
	if n.cfg == nil || n.cfg.Evm == nil {
		return nil
	}
	return n.cfg.Evm.VirtualFilters
}

func (n *Network) virtualFiltersEnabled() bool {
	vf := n.virtualFiltersConfig()
	return vf != nil && vf.Enabled
}

func (n *Network) virtualFiltersTtl() time.Duration {
	if vf := n.virtualFiltersConfig(); vf != nil && vf.Ttl > 0 {
		return vf.Ttl.Duration()
	}
	return common.DefaultVirtualFilterTtl
}

func (n *Network) virtualFiltersMaxBlockSpan() int64 {
	if vf := n.virtualFiltersConfig(); vf != nil && vf.MaxBlockSpan > 0 {
		return vf.MaxBlockSpan
	}
	return common.DefaultVirtualFilterMaxBlockSpan
}

func (n *Network) virtualFiltersEffectiveLogsSpan() int64 {
	span := n.virtualFiltersMaxBlockSpan()
	if n.cfg != nil && n.cfg.Evm != nil && n.cfg.Evm.GetLogsMaxAllowedRange > 0 {
		if span <= 0 || n.cfg.Evm.GetLogsMaxAllowedRange < span {
			span = n.cfg.Evm.GetLogsMaxAllowedRange
		}
	}
	return span
}

func (n *Network) virtualFiltersReorgWindow() int {
	if vf := n.virtualFiltersConfig(); vf != nil && vf.ReorgWindow > 0 {
		return vf.ReorgWindow
	}
	if n.cfg != nil && n.cfg.Evm != nil && n.cfg.Evm.ChainTracker != nil && n.cfg.Evm.ChainTracker.ReorgWindow > 0 {
		return n.cfg.Evm.ChainTracker.ReorgWindow
	}
	return common.DefaultVirtualFilterReorgWindow
}

func (n *Network) virtualFiltersFollowCacheHead() bool {
	if vf := n.virtualFiltersConfig(); vf != nil && vf.FollowCacheHead != nil {
		return *vf.FollowCacheHead
	}
	return true
}

func (n *Network) virtualFilterLockTtlDuration() time.Duration {
	if n.filterLockTtlOverride > 0 {
		return n.filterLockTtlOverride
	}
	return virtualFilterLockTtl
}

// computeVirtualFilterSoftStop returns the earliest time at which a multi-block
// catch-up poll with an already-verified prefix should stop fetching more
// blocks and commit its prefix, leaving headroom before both the per-filter
// lock lease expiry and any outer request/failsafe deadline on ctx.
func computeVirtualFilterSoftStop(ctx context.Context, lockDeadline time.Time, lockTtl time.Duration) time.Time {
	lockMargin := 3 * time.Second
	if quarter := lockTtl / 4; quarter < lockMargin {
		lockMargin = quarter
	}
	softStop := lockDeadline.Add(-lockMargin)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		rem := time.Until(ctxDeadline)
		ctxMargin := 3 * time.Second
		if quarter := rem / 4; quarter < ctxMargin {
			ctxMargin = quarter
		}
		if ctxMargin < 0 {
			ctxMargin = 0
		}
		ctxSoftStop := ctxDeadline.Add(-ctxMargin)
		if ctxSoftStop.Before(softStop) {
			softStop = ctxSoftStop
		}
	}
	return softStop
}

func (n *Network) virtualFilterStore() data.SharedStateRegistry {
	if n.sharedState != nil {
		return n.sharedState
	}
	n.filterFallbackOnce.Do(func() {
		ssr, err := data.NewSharedStateRegistry(n.appCtx, n.logger, &common.SharedStateConfig{
			ClusterKey: "virtual-filters-local",
			Connector: &common.ConnectorConfig{
				Driver: common.DriverMemory,
				Memory: &common.MemoryConnectorConfig{
					MaxItems:     100_000,
					MaxTotalSize: "64MB",
				},
			},
		})
		if err == nil {
			n.filterFallback = ssr
		}
	})
	return n.filterFallback
}

// virtualFilterKey embeds filterID in a Redis Cluster hash tag ({filterID}) so
// the record key and its companion distributed lock key always map to the same
// hash slot for atomic multi-key Lua CompareAndSet scripts.
func (n *Network) virtualFilterKey(filterID string) string {
	return fmt.Sprintf("vfilter/v%d/%s/%s/{%s}", virtualFilterSchemaVersion, n.projectId, n.networkId, filterID)
}

func (n *Network) countVirtualFilter(method, outcome string) {
	telemetry.CounterHandle(
		telemetry.MetricNetworkEvmVirtualFilterRequestsTotal,
		n.projectId,
		n.Label(),
		method,
		outcome,
	).Inc()
}

func virtualFilterInvalidParams(msg string) error {
	return common.NewErrJsonRpcExceptionInternal(
		int(common.JsonRpcErrorInvalidArgument),
		common.JsonRpcErrorInvalidArgument,
		msg,
		nil,
		nil,
	)
}

func generateVirtualFilterID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "0x" + hex.EncodeToString(raw[:]), nil
}

func (n *Network) forwardVirtualFilter(ctx context.Context, req *common.NormalizedRequest, method string) (*common.NormalizedResponse, error) {
	ctx, span := common.StartDetailSpan(ctx, "Network.ForwardVirtualFilter",
		trace.WithAttributes(attribute.String("filter.method", method)),
	)
	defer span.End()

	if err := n.acquireRateLimitPermit(ctx, req); err != nil {
		return nil, err
	}

	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}
	jrq.RLock()
	params := make([]interface{}, len(jrq.Params))
	copy(params, jrq.Params)
	jrq.RUnlock()

	switch method {
	case "eth_newFilter":
		return n.handleVirtualNewFilter(ctx, req, params)
	case "eth_newBlockFilter":
		return n.handleVirtualNewBlockFilter(ctx, req, params)
	case "eth_newPendingTransactionFilter":
		n.countVirtualFilter(method, vfOutcomeUnsupported)
		return nil, common.NewErrNotImplemented("eth_newPendingTransactionFilter is not supported by virtual filters; use eth_subscribe with newPendingTransactions")
	case "eth_getFilterChanges":
		return n.handleVirtualGetFilterChanges(ctx, req, params)
	case "eth_getFilterLogs":
		return n.handleVirtualGetFilterLogs(ctx, req, params)
	case "eth_uninstallFilter":
		return n.handleVirtualUninstallFilter(ctx, req, params)
	default:
		return nil, common.NewErrNotImplemented(fmt.Sprintf("unsupported virtual filter method: %s", method))
	}
}

func (n *Network) handleVirtualNewFilter(ctx context.Context, req *common.NormalizedRequest, params []interface{}) (*common.NormalizedResponse, error) {
	const method = "eth_newFilter"
	if len(params) != 1 {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("eth_newFilter requires exactly 1 filter object parameter")
	}
	obj, ok := params[0].(map[string]interface{})
	if !ok {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("eth_newFilter parameter must be an object")
	}
	if bh, exists := obj["blockHash"]; exists && bh != nil {
		if s, ok := bh.(string); !ok || strings.TrimSpace(s) != "" {
			n.countVirtualFilter(method, vfOutcomeInvalidParams)
			return nil, virtualFilterInvalidParams("blockHash is not supported in eth_newFilter")
		}
	}

	// Validate and canonicalize address/topics using go-ethereum-compatible
	// rules (including normalizing topic OR-lists containing null into position
	// wildcards and deduplicating hex values) so stored criteria match what
	// downstream eth_getLogs validation accepts.
	canonAddr, canonTopics, err := canonicalizeVirtualFilterCriteria(obj)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams(err.Error())
	}
	canonObj := make(map[string]interface{}, 2)
	if canonAddr != nil {
		canonObj["address"] = canonAddr
	}
	if canonTopics != nil {
		canonObj["topics"] = canonTopics
	}
	if err := n.checkVirtualFilterLimits(canonObj); err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	fromRaw, fromKind, fromNum, err := parseFilterBlockParam(obj["fromBlock"])
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("invalid fromBlock: " + err.Error())
	}
	toRaw, toKind, toNum, err := parseFilterBlockParam(obj["toBlock"])
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("invalid toBlock: " + err.Error())
	}
	if fromKind == blockParamConcrete && toKind == blockParamConcrete && fromNum > toNum {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("fromBlock cannot be greater than toBlock")
	}
	if fromKind == blockParamConcrete && fromNum > 0 && toKind == blockParamEarliest {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("fromBlock cannot be greater than toBlock")
	}

	var addrBytes, topicsBytes json.RawMessage
	if canonAddr != nil {
		addrBytes, err = common.SonicCfg.Marshal(canonAddr)
		if err != nil {
			n.countVirtualFilter(method, vfOutcomeInvalidParams)
			return nil, virtualFilterInvalidParams("failed to encode address filter")
		}
	}
	if canonTopics != nil {
		topicsBytes, err = common.SonicCfg.Marshal(canonTopics)
		if err != nil {
			n.countVirtualFilter(method, vfOutcomeInvalidParams)
			return nil, virtualFilterInvalidParams("failed to encode topics filter")
		}
	}

	if fromKind == blockParamSafe || toKind == blockParamSafe {
		if sel := n.safeBlockSourceSelector(); sel != "" {
			ctx = withVirtualFilterReadScope(ctx, vfReadScope{
				useUpstream:   sel,
				skipCacheRead: true,
			})
		}
	}

	headNum, headHash, finalizedBlock, err := n.virtualFilterHead(ctx, req, "eth_getLogs")
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	var cursorBlock int64
	var cursorHash string
	var history []virtualFilterCheckpoint
	var fromFloor *int64
	switch fromKind {
	case blockParamConcrete:
		cursorBlock = fromNum - 1
		floor := fromNum
		fromFloor = &floor
		if cursorBlock >= 0 && cursorBlock > finalizedBlock {
			if h := n.pinnedBlockHash(ctx, req, cursorBlock); h != "" {
				history = []virtualFilterCheckpoint{{Number: cursorBlock, Hash: h}}
			}
		}
	case blockParamEarliest:
		cursorBlock = -1
		zero := int64(0)
		fromFloor = &zero
	case blockParamFinalized:
		fin, ferr := n.resolveFinalizedBlock(ctx, req, finalizedBlock)
		if ferr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, ferr
		}
		cursorBlock = fin - 1
	case blockParamSafe:
		safeNum, _, serr := n.fetchBlockHeaderByTag(ctx, req, "safe")
		if serr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, serr
		}
		cursorBlock = safeNum - 1
	default:
		// Omitted, "latest", or "pending": start watching from the next block.
		cursorBlock = headNum
		if cursorBlock > finalizedBlock {
			if headHash == "" {
				if h, herr := n.canonicalBlockHash(ctx, req, cursorBlock); herr == nil {
					headHash = h
				}
			}
			if headHash != "" {
				cursorHash = headHash
				history = []virtualFilterCheckpoint{{Number: cursorBlock, Hash: cursorHash}}
			}
		}
	}

	var toLimit *int64
	switch toKind {
	case blockParamConcrete:
		limit := toNum
		toLimit = &limit
	case blockParamEarliest:
		zero := int64(0)
		toLimit = &zero
	}

	filterID, err := generateVirtualFilterID()
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	state := &virtualFilterState{
		Version:        virtualFilterSchemaVersion,
		Revision:       1,
		Kind:           virtualFilterKindLogs,
		UserId:         req.UserId(),
		Address:        addrBytes,
		Topics:         topicsBytes,
		FromBlock:      fromRaw,
		ToBlock:        toRaw,
		FromBlockFloor: fromFloor,
		ToBlockLimit:   toLimit,
		CursorBlock:    cursorBlock,
		CursorHash:     cursorHash,
		History:        history,
		TouchedAtMs:    time.Now().UnixMilli(),
	}
	if err := n.saveVirtualFilterState(ctx, filterID, state); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	n.countVirtualFilter(method, vfOutcomeCreated)
	return buildVirtualFilterResponse(req, filterID, common.SourceFilter, nil)
}

func (n *Network) handleVirtualNewBlockFilter(ctx context.Context, req *common.NormalizedRequest, params []interface{}) (*common.NormalizedResponse, error) {
	const method = "eth_newBlockFilter"
	if len(params) != 0 {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams("eth_newBlockFilter takes no parameters")
	}

	headNum, headHash, finalizedBlock, err := n.virtualFilterHead(ctx, req, "eth_getBlockByNumber")
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	filterID, err := generateVirtualFilterID()
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	var cursorHash string
	var history []virtualFilterCheckpoint
	if headNum > finalizedBlock {
		if headHash == "" {
			if h, herr := n.canonicalBlockHash(ctx, req, headNum); herr == nil {
				headHash = h
			}
		}
		if headHash != "" {
			cursorHash = headHash
			history = []virtualFilterCheckpoint{{Number: headNum, Hash: headHash}}
		}
	}

	state := &virtualFilterState{
		Version:     virtualFilterSchemaVersion,
		Revision:    1,
		Kind:        virtualFilterKindBlocks,
		UserId:      req.UserId(),
		CursorBlock: headNum,
		CursorHash:  cursorHash,
		History:     history,
		TouchedAtMs: time.Now().UnixMilli(),
	}
	if err := n.saveVirtualFilterState(ctx, filterID, state); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	n.countVirtualFilter(method, vfOutcomeCreated)
	return buildVirtualFilterResponse(req, filterID, common.SourceFilter, nil)
}

func (n *Network) handleVirtualUninstallFilter(ctx context.Context, req *common.NormalizedRequest, params []interface{}) (*common.NormalizedResponse, error) {
	const method = "eth_uninstallFilter"
	filterID, err := parseFilterIDParam(method, params)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	store := n.virtualFilterStore()
	if store == nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, errors.New("virtual filter store is unavailable")
	}
	// Serialize uninstall with in-flight cursor commits so a concurrent poll
	// cannot observe a pre-delete snapshot and resurrect the filter.
	lock, err := store.LockKey(ctx, n.virtualFilterKey(filterID), n.virtualFilterLockTtlDuration(), virtualFilterLockWait)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, fmt.Errorf("failed to acquire virtual filter lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = lock.Unlock(unlockCtx)
	}()

	state, _, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return buildVirtualFilterResponse(req, false, common.SourceFilter, nil)
	}

	if err := n.deleteVirtualFilterState(ctx, filterID); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	n.countVirtualFilter(method, vfOutcomeUninstalled)
	return buildVirtualFilterResponse(req, true, common.SourceFilter, nil)
}

func (n *Network) handleVirtualGetFilterLogs(ctx context.Context, req *common.NormalizedRequest, params []interface{}) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterLogs"
	filterID, err := parseFilterIDParam(method, params)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	state, _, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil || state.Kind != virtualFilterKindLogs {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}

	ctx = n.applyVirtualFilterSafeScope(ctx, state)
	if touched, terr := n.renewVirtualFilterTTL(ctx, filterID); terr != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, terr
	} else if !touched {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}

	filterObj, err := buildStoredLogsFilterObject(state)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if err := n.checkVirtualFilterLimits(filterObj); err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	// Pin open-ended toBlock ("latest"/"pending"/omitted) to CacheHead when
	// followCacheHead is active on an unscoped request, and honor
	// "finalized"/"safe"/"earliest" tags without widening them to the tip.
	headNum, _, finalizedBlock, headErr := n.virtualFilterHead(ctx, req, "eth_getLogs")
	toOpenEnded := state.ToBlockLimit == nil && isOpenEndedBlockTag(state.ToBlock)
	if toOpenEnded && vfEffectiveSelector(ctx, req) == "" && !vfForceSkipCache(ctx) && len(n.nonServers(ctx, "eth_getLogs")) == 0 && n.virtualFiltersFollowCacheHead() && n.cacheHead != nil && headErr == nil && headNum > 0 {
		hexHead := formatHexUint64(uint64(headNum))
		filterObj["toBlock"] = hexHead
		if isOpenEndedBlockTag(state.FromBlock) {
			filterObj["fromBlock"] = hexHead
		}
	} else if strings.EqualFold(state.ToBlock, "finalized") {
		if fin, ferr := n.resolveFinalizedBlock(ctx, req, finalizedBlock); ferr == nil && fin > 0 {
			filterObj["toBlock"] = formatHexUint64(uint64(fin))
		}
	}

	// Enforce the network's configured getLogsMaxAllowedRange proactively before
	// issuing the sub-request.
	if err := n.checkVirtualFilterLogsRange(ctx, req, filterObj, headNum, finalizedBlock, headErr == nil); err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	subResp, err := n.forwardVirtualFilterSubRequest(ctx, req, "eth_getLogs", []interface{}{filterObj})
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	defer subResp.Release()

	rawArr, err := extractJSONArrayResult(ctx, subResp)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if subResp.FromCache() {
		n.countVirtualFilter(method, vfOutcomeCacheHit)
	} else {
		n.countVirtualFilter(method, vfOutcomeUpstreamHit)
	}
	return buildVirtualFilterRawResponse(req, rawArr, common.SourceFilter, subResp)
}

func (n *Network) handleVirtualGetFilterChanges(ctx context.Context, req *common.NormalizedRequest, params []interface{}) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterChanges"
	filterID, err := parseFilterIDParam(method, params)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, err
	}

	// Fast lock-free read path: check whether any new block has arrived and the
	// unfinalized cursor hash (if any) is confirmed unchanged.
	state, _, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}

	ctx = n.applyVirtualFilterSafeScope(ctx, state)
	// Renew the sliding idle TTL immediately after ownership validation, before
	// head I/O (such as a slow toBlock: "safe" lookup) can cross the prior expiry.
	renewedAt := time.Now()
	if touched, terr := n.renewVirtualFilterTTL(ctx, filterID); terr != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, terr
	} else if !touched {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}
	targetHead, targetHash, finalizedBlock, err := n.resolveFilterTargetHead(ctx, req, state)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	if targetHead <= state.CursorBlock {
		unchanged, herr := n.isCursorConfirmedUnchanged(ctx, req, state, targetHead, targetHash, finalizedBlock)
		if herr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, herr
		}
		if unchanged {
			if ttl := n.virtualFiltersTtl(); ttl > 0 && time.Since(renewedAt) >= ttl/2 {
				if touched, terr := n.renewVirtualFilterTTL(ctx, filterID); terr != nil {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, terr
				} else if !touched {
					n.countVirtualFilter(method, vfOutcomeNotFound)
					return nil, common.NewErrFilterNotFound(filterID)
				}
			}
			n.countVirtualFilter(method, vfOutcomeEmptyPoll)
			return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
		}
	}

	// New blocks or a potential same-height reorg exist: serialize concurrent
	// polls and uninstalls on the same filter ID.
	store := n.virtualFilterStore()
	if store == nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, errors.New("virtual filter store is unavailable")
	}
	lockTtl := n.virtualFilterLockTtlDuration()
	lock, err := store.LockKey(ctx, n.virtualFilterKey(filterID), lockTtl, virtualFilterLockWait)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, fmt.Errorf("failed to acquire virtual filter lock: %w", err)
	}
	lockDeadline := time.Now().Add(lockTtl)
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = lock.Unlock(unlockCtx)
	}()

	// Re-read under lock in case another replica already advanced or uninstalled this filter.
	var rawLoaded []byte
	state, rawLoaded, found, err = n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}
	targetHead, targetHash, finalizedBlock, err = n.resolveFilterTargetHead(ctx, req, state)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	// Run reorg detection before short-circuiting empty polls so same-height
	// tip replacements and reorgs at a reached numeric toBlock always replay.
	fromBlock, reorged, reorgAnchor, err := n.resolveFilterStartBlock(ctx, req, state, finalizedBlock)
	if err != nil {
		if errors.Is(err, errVirtualFilterHistoryLost) {
			return nil, n.invalidateVirtualFilterState(ctx, filterID, rawLoaded, lock)
		}
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !reorged && targetHead <= state.CursorBlock {
		if touched, terr := n.renewVirtualFilterTTL(ctx, filterID); terr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, terr
		} else if !touched {
			n.countVirtualFilter(method, vfOutcomeNotFound)
			return nil, common.NewErrFilterNotFound(filterID)
		}
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
		return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
	}

	endBlock := targetHead
	maxSpan := n.virtualFiltersMaxBlockSpan()
	if state.Kind == virtualFilterKindLogs {
		maxSpan = n.virtualFiltersEffectiveLogsSpan()
	}
	if maxSpan > 0 && endBlock >= fromBlock && endBlock-fromBlock+1 > maxSpan {
		endBlock = fromBlock + maxSpan - 1
	}

	switch state.Kind {
	case virtualFilterKindLogs:
		return n.advanceLogsFilter(ctx, req, filterID, rawLoaded, state, lock, lockDeadline, fromBlock, endBlock, targetHead, targetHash, finalizedBlock, reorged, reorgAnchor)
	case virtualFilterKindBlocks:
		return n.advanceBlocksFilter(ctx, req, filterID, rawLoaded, state, lock, lockDeadline, fromBlock, endBlock, finalizedBlock, reorged, reorgAnchor)
	default:
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, fmt.Errorf("unknown virtual filter kind %q", state.Kind)
	}
}

func (n *Network) virtualFiltersMaxHistory() int {
	w := n.virtualFiltersReorgWindow() + 1
	if w < maxVirtualFilterHistory {
		w = maxVirtualFilterHistory
	}
	return w
}

func (n *Network) virtualFilterLogsMaxResponseBytes() int64 {
	if n == nil || n.cfg == nil || n.cfg.Evm == nil {
		return 0
	}
	return n.cfg.Evm.GetLogsMaxResponseBytes
}

func jsonArrayPayloadSize(raw []byte) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return int64(len(trimmed)), len(trimmed) > 0
	}
	inner := bytes.TrimSpace(trimmed[1 : len(trimmed)-1])
	if len(inner) == 0 {
		return 0, false
	}
	return int64(len(inner)), true
}

func (n *Network) advanceLogsFilter(
	ctx context.Context,
	req *common.NormalizedRequest,
	filterID string,
	rawLoaded []byte,
	state *virtualFilterState,
	lock data.DistributedLock,
	lockDeadline time.Time,
	fromBlock, endBlock, targetHead int64,
	targetHash string,
	finalizedBlock int64,
	reorged bool,
	reorgAnchor *virtualFilterCheckpoint,
) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterChanges"

	maxRespBytes := n.virtualFilterLogsMaxResponseBytes()
	var removedLogs []json.RawMessage
	cumRespBytes := int64(2) // outer "[]"
	hasRespItem := false
	if reorged {
		if state.TruncatedUpTo >= fromBlock {
			// Unfinalized delivered logs in the reorged range exceeded the
			// per-filter retention cap, so we cannot emit complete
			// `removed: true` retractions. Fail closed via fenced invalidation
			// so a stale holder can never delete a newer poll's filter.
			return nil, n.invalidateVirtualFilterState(ctx, filterID, rawLoaded, lock)
		}
		var rerr error
		removedLogs, rerr = collectRemovedLogsFromDelivered(state.Delivered, fromBlock)
		if rerr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, rerr
		}
		for _, entry := range removedLogs {
			if hasRespItem {
				cumRespBytes++
			}
			cumRespBytes += int64(len(entry))
			hasRespItem = true
		}
		if maxRespBytes > 0 && cumRespBytes > maxRespBytes {
			// Retained orphan retractions alone exceed the configured response
			// byte cap so no poll can ever deliver complete removals within
			// budget. Fail closed via fenced invalidation (matching truncation)
			// so the caller resets the filter cleanly instead of looping.
			return nil, n.invalidateVirtualFilterState(ctx, filterID, rawLoaded, lock)
		}
	}

	addPieceIfFits := func(raw []byte) (int64, bool, bool) {
		pieceBytes, pieceHas := jsonArrayPayloadSize(raw)
		nextBytes := cumRespBytes
		nextHas := hasRespItem
		if pieceHas {
			if nextHas {
				nextBytes++
			}
			nextBytes += pieceBytes
			nextHas = true
		}
		return nextBytes, nextHas, maxRespBytes <= 0 || nextBytes <= maxRespBytes
	}

	// Lease- and deadline-aware soft stop matching advanceBlocksFilter so slow
	// multi-block catch-up polls commit a verified prefix before either the
	// lock lease or the outer request/failsafe timeout expires.
	softStop := computeVirtualFilterSoftStop(ctx, lockDeadline, n.virtualFilterLockTtlDuration())

	var (
		rawLogs           []byte = []byte("[]")
		subResp           *common.NormalizedResponse
		upstreamSubResp   *common.NormalizedResponse
		endHash           string
		endHashBlock      int64 = -1
		resolvedUnfin     []virtualFilterCheckpoint
		finalizedBoundary *virtualFilterCheckpoint
		scannedNulls      []int64
		incomingBlocks    []virtualFilterDeliveredBlock
		servedFromCache   bool
	)

	defer func() {
		if subResp != nil {
			subResp.Release()
		}
		if upstreamSubResp != nil {
			upstreamSubResp.Release()
		}
	}()

	hashBoundReplay := reorged || (state.ReorgReplayUntil > 0 && fromBlock <= state.ReorgReplayUntil)
	targetReplayUntil := state.ReorgReplayUntil
	if reorged {
		// Persist the outstanding affected range through the original cursor
		// (and any finalized replacement heights) regardless of finality at
		// detection, so if finality advances between bounded replay polls the
		// remaining heights stay hash-bound and never hit stale numbered caches.
		affectedUntil := state.CursorBlock
		if fromBlock <= finalizedBlock && finalizedBlock > affectedUntil {
			affectedUntil = finalizedBlock
		}
		if affectedUntil > targetReplayUntil {
			targetReplayUntil = affectedUntil
		}
	}

	// commitReorgRetractionsOnly delivers only the already-verified removedLogs
	// (which fit under maxRespBytes) and rewinds the filter cursor to
	// fromBlock-1 so the next poll can deliver the replacement blocks cleanly
	// without repeating the same removals or exceeding getLogsMaxResponseBytes.
	commitReorgRetractionsOnly := func() (*common.NormalizedResponse, error) {
		outBytes, oerr := combineRemovedAndCanonicalLogs(removedLogs, []byte("[]"))
		if oerr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, oerr
		}
		if maxRespBytes > 0 && int64(len(outBytes)) > maxRespBytes {
			return nil, n.invalidateVirtualFilterState(ctx, filterID, rawLoaded, lock)
		}
		rewindBlock := fromBlock - 1
		state.Delivered = filterDeliveredBlocks(state.Delivered, finalizedBlock, true, fromBlock)
		if state.TruncatedUpTo <= finalizedBlock {
			state.TruncatedUpTo = 0
		}
		state.History = trimFilterHistoryBefore(state.History, fromBlock)
		state.CursorBlock = rewindBlock
		state.CursorHash = ""
		state.CursorHashBlock = nil
		state.ScannedNullRounds = trimNullRoundsBefore(state.ScannedNullRounds, fromBlock)
		if targetReplayUntil > rewindBlock {
			state.ReorgReplayUntil = targetReplayUntil
		} else {
			state.ReorgReplayUntil = 0
		}
		if rewindBlock > finalizedBlock && rewindBlock >= 0 {
			var rewindHash string
			for i := len(state.History) - 1; i >= 0; i-- {
				if state.History[i].Number == rewindBlock && state.History[i].Hash != "" {
					rewindHash = state.History[i].Hash
					break
				}
			}
			if rewindHash == "" {
				var herr error
				rewindHash, herr = n.canonicalBlockHash(ctx, req, rewindBlock)
				if herr != nil && !isConfirmedPermanentBlockGap(herr) {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, herr
				}
			}
			if rewindHash != "" {
				state.CursorHash = rewindHash
				state.History = upsertFilterCheckpoint(state.History, rewindBlock, rewindHash, n.virtualFiltersMaxHistory())
			}
		}
		if cerr := n.commitVirtualFilterState(ctx, filterID, rawLoaded, state, lock); cerr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, cerr
		}
		n.countVirtualFilter(method, vfOutcomeReorgReplay)
		return buildVirtualFilterRawResponse(req, outBytes, common.SourceFilter, nil)
	}

	if endBlock >= fromBlock {
		switch {
		case !hashBoundReplay && endBlock <= finalizedBlock:
			// Finalized non-reorg range is immutable: fetch via ranged eth_getLogs,
			// shrinking the range when getLogsMaxResponseBytes would be exceeded
			// so clients far behind finality make bounded progress across polls.
			finResp, finRaw, actualEnd, ferr := n.fetchFinalizedLogsBounded(ctx, req, state, fromBlock, endBlock, maxRespBytes, addPieceIfFits)
			if ferr != nil {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, ferr
			}
			servedFromCache = finResp.FromCache()
			if servedFromCache {
				subResp = finResp
			} else {
				upstreamSubResp = finResp
			}
			rawLogs = finRaw
			endBlock = actualEnd

		default:
			// Unfinalized range OR reorg replay (including when the replacement
			// branch already finalized before the next poll or spans multiple
			// replay polls): read any non-reorg finalized prefix via bounded
			// ranged eth_getLogs, and read EVERY unfinalized or reorg-replayed
			// block directly by its canonical EIP-234 blockHash so lagging/stale
			// caches can never serve old-branch logs or empty [] for replacement
			// heights.
			unfinStart := fromBlock
			if !hashBoundReplay {
				unfinStart = max(fromBlock, finalizedBlock+1)
			}
			if endBlock-unfinStart+1 > maxVirtualFilterHistory {
				endBlock = unfinStart + maxVirtualFilterHistory - 1
			}

			var logParts [][]byte
			allPartsFromCache := true
			completedEnd := fromBlock - 1
			var completedBlocks []virtualFilterCheckpoint
			finalizedPrefixShrunk := false

			// 1. Non-reorg finalized prefix (immutable) via bounded ranged eth_getLogs.
			if !hashBoundReplay && fromBlock <= finalizedBlock {
				finResp, finRaw, actualFinEnd, ferr := n.fetchFinalizedLogsBounded(ctx, req, state, fromBlock, finalizedBlock, maxRespBytes, addPieceIfFits)
				if ferr != nil {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, ferr
				}
				nextBytes, nextHas, _ := addPieceIfFits(finRaw)
				if !finResp.FromCache() {
					allPartsFromCache = false
					upstreamSubResp = finResp
				} else {
					subResp = finResp
				}
				cumRespBytes = nextBytes
				hasRespItem = nextHas
				logParts = append(logParts, finRaw)
				completedEnd = actualFinEnd
				if actualFinEnd < finalizedBlock {
					endBlock = actualFinEnd
					finalizedPrefixShrunk = true
				}
			}

			if !finalizedPrefixShrunk {
				// 2. Resolve one connected canonical chain of unfinalized or
				//    reorg-replayed block hashes across [unfinStart .. endBlock].
				chainBlocks, resolvedNulls, boundaryCP, resolvedEnd, err := n.resolveConnectedUnfinalizedBlocks(ctx, req, state, fromBlock, unfinStart, endBlock, finalizedBlock, targetHead, targetHash, reorged, reorgAnchor, softStop)
				if err != nil {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, err
				}
				if resolvedEnd < unfinStart {
					if hashBoundReplay || fromBlock > finalizedBlock {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, errVirtualFilterBranchMismatch
					}
					endBlock = finalizedBlock
				} else {
					endBlock = resolvedEnd
				}
				finalizedBoundary = boundaryCP
				scannedNulls = resolvedNulls

				// 3. Query each unfinalized block by its canonical EIP-234
				//    blockHash (retaining cache eligibility for hash-bound cache
				//    connectors while honoring skip-cache-read directives and
				//    safeBlockSource scope). Stop early with a verified prefix
				//    if the lock lease nears expiry or getLogsMaxResponseBytes
				//    would be crossed.
				stoppedEarly := false
				var maxCallDur time.Duration
				for i, cp := range chainBlocks {
					havePrefix := i > 0 || completedEnd >= fromBlock
					if havePrefix {
						rem := time.Until(softStop)
						if rem <= 0 || (maxCallDur > 0 && rem < maxCallDur) {
							stoppedEarly = true
							break
						}
					}
					bhObj, err := buildStoredLogsFilterObject(state)
					if err != nil {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, err
					}
					delete(bhObj, "fromBlock")
					delete(bhObj, "toBlock")
					bhObj["blockHash"] = cp.Hash
					bhCtx := withVirtualFilterReadScope(ctx, vfReadScope{
						useUpstream:    vfEffectiveSelector(ctx, req),
						skipCacheRead:  vfForceSkipCache(ctx),
						evmBlockNumber: cp.Number,
					})
					callCtx := bhCtx
					var callCancel context.CancelFunc
					if havePrefix {
						callCtx, callCancel = context.WithDeadline(bhCtx, softStop)
					}
					callStart := time.Now()
					bhResp, err := n.forwardVirtualFilterSubRequest(callCtx, req, "eth_getLogs", []interface{}{bhObj})
					callDur := time.Since(callStart)
					// Check deadline expiry BEFORE cancelling callCtx so an
					// immediate upstream/split error is never mistaken for a
					// lease-deadline soft stop.
					callDeadlineHit := callCtx.Err() != nil
					if callCancel != nil {
						callCancel()
					}
					if err != nil {
						if havePrefix && ((callDeadlineHit && ctx.Err() == nil) || isVirtualFilterLocalRateLimitError(err)) {
							stoppedEarly = true
							break
						}
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, err
					}
					if callDur > maxCallDur {
						maxCallDur = callDur
					}
					bhRaw, err := extractJSONArrayResult(ctx, bhResp)
					if err != nil {
						bhResp.Release()
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, err
					}
					blkGroups, err := groupUnfinalizedLogsByBlock(bhRaw, -1)
					if err != nil {
						bhResp.Release()
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, err
					}
					// Reject any misbehaving source that returned logs from a
					// different block or branch than the requested blockHash.
					for _, bg := range blkGroups {
						if bg.Number != cp.Number || (bg.Hash != "" && !strings.EqualFold(bg.Hash, cp.Hash)) {
							bhResp.Release()
							n.countVirtualFilter(method, vfOutcomeError)
							return nil, errVirtualFilterBranchMismatch
						}
					}
					nextBytes, nextHas, fits := addPieceIfFits(bhRaw)
					if !fits {
						bhResp.Release()
						if completedEnd >= fromBlock {
							stoppedEarly = true
							break
						}
						if reorged && len(removedLogs) > 0 {
							return commitReorgRetractionsOnly()
						}
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, common.NewErrGetLogsExceededMaxAllowedResponseSize(nextBytes, maxRespBytes)
					}
					if !bhResp.FromCache() {
						allPartsFromCache = false
						if upstreamSubResp != nil {
							upstreamSubResp.Release()
						}
						upstreamSubResp = bhResp
					} else {
						if subResp != nil {
							subResp.Release()
						}
						subResp = bhResp
					}
					cumRespBytes = nextBytes
					hasRespItem = nextHas
					logParts = append(logParts, bhRaw)
					completedBlocks = append(completedBlocks, cp)
					completedEnd = cp.Number
				}
				if stoppedEarly {
					endBlock = completedEnd
				} else if len(completedBlocks) > 0 && endBlock > finalizedBlock {
					// Keep trailing unfinalized null rounds outside the committed
					// cursor whenever at least one real block was delivered, so a
					// reorg that fills a trailing null round without replacing
					// the preceding real block can never be skipped.
					if lastReal := completedBlocks[len(completedBlocks)-1].Number; lastReal < endBlock {
						endBlock = lastReal
					}
				}

				// 4. Post-read branch verification: confirm no mid-poll reorg
				//    invalidated any completed block or the last real checkpoint.
				for _, cp := range completedBlocks {
					if post := n.pinnedBlockHash(ctx, req, cp.Number); post != "" && !strings.EqualFold(post, cp.Hash) {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, errVirtualFilterBranchMismatch
					}
				}
				if len(completedBlocks) > 0 {
					lastCP := completedBlocks[len(completedBlocks)-1]
					postEndHash, herr := n.canonicalBlockHash(ctx, req, lastCP.Number)
					if herr != nil {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, herr
					}
					if postEndHash == "" || !strings.EqualFold(postEndHash, lastCP.Hash) {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, errVirtualFilterBranchMismatch
					}
					if lastCP.Number > finalizedBlock {
						endHash = postEndHash
						endHashBlock = lastCP.Number
					}
				} else if endBlock > finalizedBlock {
					// Every scanned unfinalized height in this chunk was a
					// confirmed permanent gap (e.g. Filecoin null round with
					// MaxBlockSpan=1, including a reorg replay that retracted
					// an orphaned block now replaced by a null round): retain
					// and re-verify the surviving unfinalized real ancestor so
					// future polls still detect reorgs replacing that ancestor.
					var prevBlock int64 = -1
					var prevHash string
					if !reorged && state.CursorHash != "" && state.cursorHashBlock() > finalizedBlock {
						prevBlock = state.cursorHashBlock()
						prevHash = state.CursorHash
					} else if reorged {
						prevBlock, prevHash = highestUnfinalizedAncestor(state.History, fromBlock, finalizedBlock)
					}
					if prevBlock > finalizedBlock && prevHash != "" {
						postPrevHash, herr := n.canonicalBlockHash(ctx, req, prevBlock)
						if herr != nil {
							n.countVirtualFilter(method, vfOutcomeError)
							return nil, herr
						}
						if postPrevHash == "" || !strings.EqualFold(postPrevHash, prevHash) {
							n.countVirtualFilter(method, vfOutcomeError)
							return nil, errVirtualFilterBranchMismatch
						}
						endHash = postPrevHash
						endHashBlock = prevBlock
					}
				}
				resolvedUnfin = completedBlocks
			}

			var cerr error
			rawLogs, cerr = concatJSONArrays(logParts...)
			if cerr != nil {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, cerr
			}
			incomingBlocks, cerr = groupUnfinalizedLogsByBlock(rawLogs, finalizedBlock)
			if cerr != nil {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, cerr
			}
			servedFromCache = allPartsFromCache && len(logParts) > 0
		}
	} else if endBlock > finalizedBlock {
		// Rare chain-shrink reorg where endBlock < fromBlock.
		var herr error
		if endBlock == targetHead && targetHash != "" {
			endHash = targetHash
			endHashBlock = endBlock
		} else {
			endHash, herr = n.canonicalBlockHash(ctx, req, endBlock)
			if herr != nil {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, herr
			}
			if endHash != "" {
				endHashBlock = endBlock
			}
		}
	}

	outBytes, err := combineRemovedAndCanonicalLogs(removedLogs, rawLogs)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if maxRespBytes > 0 && int64(len(outBytes)) > maxRespBytes {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, common.NewErrGetLogsExceededMaxAllowedResponseSize(int64(len(outBytes)), maxRespBytes)
	}

	retained := filterDeliveredBlocks(state.Delivered, finalizedBlock, reorged, fromBlock)
	if state.TruncatedUpTo <= finalizedBlock {
		state.TruncatedUpTo = 0
	}
	mergedDelivered, droppedUpTo := mergeDeliveredBlocksBounded(retained, incomingBlocks, maxVirtualFilterRetainedLogBytes)
	if droppedUpTo > state.TruncatedUpTo {
		state.TruncatedUpTo = droppedUpTo
	}
	state.Delivered = mergedDelivered

	if endBlock >= fromBlock && (state.FirstDelivered == nil || fromBlock < *state.FirstDelivered) {
		fd := fromBlock
		state.FirstDelivered = &fd
	}
	state.CursorBlock = endBlock
	if targetReplayUntil > endBlock {
		state.ReorgReplayUntil = targetReplayUntil
	} else {
		state.ReorgReplayUntil = 0
	}
	if endHash != "" && endHashBlock >= 0 {
		state.CursorHash = endHash
		if endHashBlock != endBlock {
			cb := endHashBlock
			state.CursorHashBlock = &cb
		} else {
			state.CursorHashBlock = nil
		}
	} else {
		state.CursorHash = ""
		state.CursorHashBlock = nil
	}
	if reorged {
		state.History = trimFilterHistoryBefore(state.History, fromBlock)
		state.ScannedNullRounds = trimNullRoundsBefore(state.ScannedNullRounds, fromBlock)
	}
	// Track scanned unfinalized null rounds independently of CursorHash when
	// no real block was delivered past them (e.g. explicit fromBlock on a gap
	// or a finalized predecessor); once a real block is delivered at/past them,
	// its hash commits to the entire history below it so trailing nulls clear.
	if len(resolvedUnfin) > 0 || endBlock <= finalizedBlock {
		state.ScannedNullRounds = nil
	} else {
		state.ScannedNullRounds = mergeScannedNullRounds(state.ScannedNullRounds, scannedNulls, finalizedBlock, endBlock)
	}
	// Record pinned and resolved unfinalized checkpoints across the advanced span
	// so reorgs up to the full configured reorgWindow find an exact surviving
	// ancestor even on empty blocks. When entering the unfinalized range with no
	// earlier checkpoint in History, also retain the verified finalized boundary
	// predecessor so a shallow 1-block reorg on F+1 never unwinds into finalized
	// heights or invalidates the filter.
	maxHist := n.virtualFiltersMaxHistory()
	if endBlock > finalizedBlock && len(resolvedUnfin) > 0 {
		firstUnfin := resolvedUnfin[0].Number
		if firstUnfin > finalizedBlock && finalizedBlock >= 0 && highestCheckpointBefore(state.History, firstUnfin) < finalizedBlock {
			if finalizedBoundary == nil || finalizedBoundary.Hash == "" {
				bFloor := int64(0)
				if state.FirstDelivered != nil && *state.FirstDelivered > bFloor {
					bFloor = *state.FirstDelivered
				}
				bCP, berr := n.resolveFinalizedBoundaryCheckpoint(ctx, req, finalizedBlock, bFloor)
				if berr != nil {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, berr
				}
				finalizedBoundary = bCP
			}
			if finalizedBoundary != nil && finalizedBoundary.Hash != "" && finalizedBoundary.Number < firstUnfin {
				state.History = upsertFilterCheckpoint(state.History, finalizedBoundary.Number, finalizedBoundary.Hash, maxHist)
			}
		}
	}
	if endBlock > finalizedBlock && endBlock >= fromBlock {
		unfinStart := max(fromBlock, finalizedBlock+1)
		if endBlock-unfinStart+1 > int64(maxHist) {
			unfinStart = endBlock - int64(maxHist) + 1
		}
		for b := unfinStart; b < endBlock; b++ {
			if ph := n.pinnedBlockHash(ctx, req, b); ph != "" {
				state.History = upsertFilterCheckpoint(state.History, b, ph, maxHist)
			}
		}
	}
	for _, cp := range resolvedUnfin {
		if cp.Hash != "" && cp.Number > finalizedBlock {
			state.History = upsertFilterCheckpoint(state.History, cp.Number, cp.Hash, maxHist)
		}
	}
	for _, blk := range incomingBlocks {
		if blk.Hash != "" {
			state.History = upsertFilterCheckpoint(state.History, blk.Number, blk.Hash, maxHist)
		}
	}
	if endHash != "" && endHashBlock >= 0 {
		state.History = upsertFilterCheckpoint(state.History, endHashBlock, endHash, maxHist)
	}

	if err := n.commitVirtualFilterState(ctx, filterID, rawLoaded, state, lock); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	switch {
	case reorged:
		n.countVirtualFilter(method, vfOutcomeReorgReplay)
	case servedFromCache:
		n.countVirtualFilter(method, vfOutcomeCacheHit)
	default:
		n.countVirtualFilter(method, vfOutcomeUpstreamHit)
	}
	respSource := subResp
	if !servedFromCache {
		respSource = upstreamSubResp
	}
	return buildVirtualFilterRawResponse(req, outBytes, common.SourceFilter, respSource)
}

// fetchFinalizedLogsBounded fetches finalized logs for [fromBlock .. toBlock],
// halving the range whenever getLogsMaxResponseBytes would be exceeded so
// finalized catch-up always makes bounded progress across polls whenever a
// single block fits within the configured response budget. Finalized numbered
// reads bypass cache so pre-finality unfinalized cache policies or lagging
// replicas cannot serve stale empty/old-branch results without branch evidence.
func (n *Network) fetchFinalizedLogsBounded(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
	fromBlock, toBlock, maxRespBytes int64,
	addPieceIfFits func([]byte) (int64, bool, bool),
) (*common.NormalizedResponse, []byte, int64, error) {
	finCtx := withVirtualFilterReadScope(ctx, vfReadScope{
		useUpstream:   vfEffectiveSelector(ctx, req),
		skipCacheRead: true,
	})
	curTo := toBlock
	for {
		filterObj, err := buildStoredLogsFilterObject(state)
		if err != nil {
			return nil, nil, curTo, err
		}
		filterObj["fromBlock"] = formatHexUint64(uint64(fromBlock))
		filterObj["toBlock"] = formatHexUint64(uint64(curTo))
		resp, err := n.forwardVirtualFilterSubRequest(finCtx, req, "eth_getLogs", []interface{}{filterObj})
		if err != nil {
			if maxRespBytes > 0 && curTo > fromBlock && common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedResponseSize) {
				curTo = fromBlock + (curTo-fromBlock)/2
				continue
			}
			return nil, nil, curTo, err
		}
		raw, err := extractJSONArrayResult(ctx, resp)
		if err != nil {
			resp.Release()
			return nil, nil, curTo, err
		}
		if nextBytes, _, fits := addPieceIfFits(raw); !fits {
			resp.Release()
			if curTo > fromBlock {
				curTo = fromBlock + (curTo-fromBlock)/2
				continue
			}
			return nil, nil, curTo, common.NewErrGetLogsExceededMaxAllowedResponseSize(nextBytes, maxRespBytes)
		}
		return resp, raw, curTo, nil
	}
}

// resolveConnectedUnfinalizedBlocks resolves canonical block hashes across
// [unfinStart .. endBlock] using a single tracker view snapshot, parent-hash
// continuity verification across fetched headers and fetched->pinned boundaries,
// and a lease-aware softStop bound.
func (n *Network) resolveConnectedUnfinalizedBlocks(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
	fromBlock, unfinStart, endBlock, finalizedBlock, targetHead int64,
	targetHash string,
	reorged bool,
	reorgAnchor *virtualFilterCheckpoint,
	softStop time.Time,
) ([]virtualFilterCheckpoint, []int64, *virtualFilterCheckpoint, int64, error) {
	var snapView evm.View
	hasSnapView := false
	if t := n.virtualFilterTracker(ctx, req); t != nil {
		snapView = t.View()
		hasSnapView = true
	}
	snapPin := func(blockNum int64) string {
		if !hasSnapView || blockNum < 0 {
			return ""
		}
		c, pinned := snapView.PinAt(uint64(blockNum))
		if !pinned || c.Hash == ([32]byte{}) {
			return ""
		}
		return "0x" + hex.EncodeToString(c.Hash[:])
	}

	unfinHdrCtx := withVirtualFilterReadScope(ctx, vfReadScope{
		useUpstream:   vfEffectiveSelector(ctx, req),
		skipCacheRead: true,
	})

	var (
		prevBlockNum      int64
		prevBlockHash     string
		prevBlockValid    bool
		finalizedBoundary *virtualFilterCheckpoint
	)
	if reorged && reorgAnchor != nil && reorgAnchor.Hash != "" && reorgAnchor.Number < unfinStart {
		// Carry the walkback-verified common ancestor into the replay read so a
		// second reorg replacing that ancestor before snapshot capture cannot
		// commit a suffix without retracting the ancestor.
		prevBlockNum = reorgAnchor.Number
		prevBlockHash = reorgAnchor.Hash
		prevBlockValid = true
	} else if unfinStart > fromBlock {
		// A finalized prefix [fromBlock .. unfinStart-1] was already read before
		// this unfinalized walk: anchor parent continuity to the last real block
		// of that finalized prefix (NOT the pre-prefix CursorHash), skipping
		// cache so stale pre-finality header entries cannot poison the anchor.
		for anchor := unfinStart - 1; anchor >= fromBlock; anchor-- {
			if ph := snapPin(anchor); ph != "" {
				prevBlockNum = anchor
				prevBlockHash = ph
				prevBlockValid = true
				finalizedBoundary = &virtualFilterCheckpoint{Number: anchor, Hash: ph}
				break
			}
			ah, _, ahResp, aerr := n.fetchBlockHeaderByNumber(unfinHdrCtx, req, anchor)
			if ahResp != nil {
				ahResp.Release()
			}
			if aerr != nil {
				if isConfirmedPermanentBlockGap(aerr) {
					continue
				}
				if isVirtualFilterLocalRateLimitError(aerr) {
					return nil, nil, nil, unfinStart - 1, nil
				}
				return nil, nil, nil, unfinStart - 1, aerr
			}
			if ah != "" {
				prevBlockNum = anchor
				prevBlockHash = ah
				prevBlockValid = true
				finalizedBoundary = &virtualFilterCheckpoint{Number: anchor, Hash: ah}
				break
			}
			break
		}
		if !prevBlockValid && !reorged && state.CursorHash != "" && state.cursorHashBlock() < fromBlock {
			prevBlockNum = state.cursorHashBlock()
			prevBlockHash = state.CursorHash
			prevBlockValid = true
		}
	} else if !reorged && state.CursorHash != "" && state.cursorHashBlock() < unfinStart {
		// No finalized prefix: seed parent continuity with the last real
		// checkpoint (including across trailing null rounds scanned earlier).
		prevBlockNum = state.cursorHashBlock()
		prevBlockHash = state.CursorHash
		prevBlockValid = true
	} else if unfinStart > 0 {
		if ph := snapPin(unfinStart - 1); ph != "" {
			prevBlockNum = unfinStart - 1
			prevBlockHash = ph
			prevBlockValid = true
			if unfinStart-1 <= finalizedBlock {
				finalizedBoundary = &virtualFilterCheckpoint{Number: unfinStart - 1, Hash: ph}
			}
		}
	}

	out := make([]virtualFilterCheckpoint, 0, endBlock-unfinStart+1)
	var scannedNulls []int64
	lastResolved := unfinStart - 1
	var maxHdrDur time.Duration
	for b := unfinStart; b <= endBlock; b++ {
		havePrefix := lastResolved >= unfinStart || unfinStart > fromBlock
		if !softStop.IsZero() && havePrefix {
			rem := time.Until(softStop)
			if rem <= 0 || (maxHdrDur > 0 && rem < maxHdrDur) {
				break
			}
		}
		if h := snapPin(b); h != "" {
			if prevBlockValid && prevBlockNum < b && prevBlockHash != "" {
				if prevPin := snapPin(prevBlockNum); prevPin != "" {
					if !strings.EqualFold(prevPin, prevBlockHash) {
						return nil, nil, finalizedBoundary, lastResolved, errVirtualFilterBranchMismatch
					}
				} else {
					// Boundary between an unpinned preceding real block (even
					// across confirmed null rounds) and a pinned block b: verify
					// header b's actual parentHash directly from canonical upstreams.
					hdrCtx := unfinHdrCtx
					var hdrCancel context.CancelFunc
					if !softStop.IsZero() && havePrefix {
						hdrCtx, hdrCancel = context.WithDeadline(unfinHdrCtx, softStop)
					}
					hdrStart := time.Now()
					hdrHash, parentHash, hdrResp, herr := n.fetchBlockHeaderByNumber(hdrCtx, req, b)
					hdrDur := time.Since(hdrStart)
					hdrDeadlineHit := hdrCtx.Err() != nil
					if hdrCancel != nil {
						hdrCancel()
					}
					if hdrResp != nil {
						hdrResp.Release()
					}
					if herr != nil {
						if havePrefix && ((hdrDeadlineHit && ctx.Err() == nil) || isVirtualFilterLocalRateLimitError(herr)) {
							break
						}
						return nil, nil, finalizedBoundary, lastResolved, herr
					}
					if hdrDur > maxHdrDur {
						maxHdrDur = hdrDur
					}
					if hdrHash == "" || !strings.EqualFold(hdrHash, h) || parentHash == "" || !strings.EqualFold(parentHash, prevBlockHash) {
						return nil, nil, finalizedBoundary, lastResolved, errVirtualFilterBranchMismatch
					}
				}
			}
			if b == targetHead && targetHash != "" && !strings.EqualFold(h, targetHash) {
				return nil, nil, finalizedBoundary, lastResolved, errVirtualFilterBranchMismatch
			}
			out = append(out, virtualFilterCheckpoint{Number: b, Hash: h})
			lastResolved = b
			prevBlockNum = b
			prevBlockHash = h
			prevBlockValid = true
			continue
		}

		hdrCtx := unfinHdrCtx
		var hdrCancel context.CancelFunc
		if !softStop.IsZero() && havePrefix {
			hdrCtx, hdrCancel = context.WithDeadline(unfinHdrCtx, softStop)
		}
		hdrStart := time.Now()
		h, parentHash, hdrResp, err := n.fetchBlockHeaderByNumber(hdrCtx, req, b)
		hdrDur := time.Since(hdrStart)
		hdrDeadlineHit := hdrCtx.Err() != nil
		if hdrCancel != nil {
			hdrCancel()
		}
		if hdrResp != nil {
			hdrResp.Release()
		}
		if err != nil {
			if isConfirmedPermanentBlockGap(err) {
				// Preserve prevBlockNum/prevBlockHash/prevBlockValid across
				// confirmed Filecoin null rounds so the next real block's
				// parentHash is still verified against the preceding real block.
				lastResolved = b
				if b > finalizedBlock {
					scannedNulls = append(scannedNulls, b)
				}
				continue
			}
			if havePrefix && ((hdrDeadlineHit && ctx.Err() == nil) || isVirtualFilterLocalRateLimitError(err)) {
				break
			}
			return nil, nil, finalizedBoundary, lastResolved, err
		}
		if hdrDur > maxHdrDur {
			maxHdrDur = hdrDur
		}
		if h == "" {
			break
		}
		if prevBlockValid && prevBlockNum < b && prevBlockHash != "" && parentHash != "" && !strings.EqualFold(parentHash, prevBlockHash) {
			return nil, nil, finalizedBoundary, lastResolved, errVirtualFilterBranchMismatch
		}
		if b == targetHead && targetHash != "" && !strings.EqualFold(h, targetHash) {
			return nil, nil, finalizedBoundary, lastResolved, errVirtualFilterBranchMismatch
		}
		out = append(out, virtualFilterCheckpoint{Number: b, Hash: h})
		lastResolved = b
		prevBlockNum = b
		prevBlockHash = h
		prevBlockValid = true
	}
	return out, scannedNulls, finalizedBoundary, lastResolved, nil
}

func (n *Network) advanceBlocksFilter(
	ctx context.Context,
	req *common.NormalizedRequest,
	filterID string,
	rawLoaded []byte,
	state *virtualFilterState,
	lock data.DistributedLock,
	lockDeadline time.Time,
	fromBlock, endBlock int64,
	finalizedBlock int64,
	reorged bool,
	reorgAnchor *virtualFilterCheckpoint,
) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterChanges"

	targetReplayUntil := state.ReorgReplayUntil
	if reorged {
		affectedUntil := state.CursorBlock
		if fromBlock <= finalizedBlock && finalizedBlock > affectedUntil {
			affectedUntil = finalizedBlock
		}
		if affectedUntil > targetReplayUntil {
			targetReplayUntil = affectedUntil
		}
	}

	var hashes []string
	var deliveredCheckpoints []virtualFilterCheckpoint
	if endBlock >= fromBlock {
		hashes = make([]string, 0, endBlock-fromBlock+1)
	} else {
		hashes = []string{}
	}
	lastDelivered := fromBlock - 1
	lastRealBlock := int64(-1)
	var lastRealHash string
	if !reorged && state.CursorHash != "" && state.cursorHashBlock() > finalizedBlock {
		lastRealBlock = state.cursorHashBlock()
		lastRealHash = state.CursorHash
	} else if reorged {
		if ancNum, ancHash := highestUnfinalizedAncestor(state.History, fromBlock, finalizedBlock); ancNum > finalizedBlock && ancHash != "" {
			lastRealBlock = ancNum
			lastRealHash = ancHash
		}
	}
	var lastSubResp *common.NormalizedResponse
	var lastUpstreamSubResp *common.NormalizedResponse
	var scannedNulls []int64
	allFromCache := true

	defer func() {
		if lastSubResp != nil {
			lastSubResp.Release()
		}
		if lastUpstreamSubResp != nil {
			lastUpstreamSubResp.Release()
		}
	}()

	// Snapshot the scoped tracker view once before reading blocks so every pin
	// lookup in this poll comes from a single branch view.
	var snapView evm.View
	hasSnapView := false
	if t := n.virtualFilterTracker(ctx, req); t != nil {
		snapView = t.View()
		hasSnapView = true
	}
	snapPin := func(blockNum int64) string {
		if !hasSnapView || blockNum < 0 {
			return ""
		}
		c, pinned := snapView.PinAt(uint64(blockNum))
		if !pinned || c.Hash == ([32]byte{}) {
			return ""
		}
		return "0x" + hex.EncodeToString(c.Hash[:])
	}

	// Track parent-child continuity across consecutive blocks in this poll so a
	// mid-poll reorg can never commit hashes from two different branches under
	// a single cursor.
	var (
		prevBlockNum       int64
		prevBlockHash      string
		prevBlockValid     bool
		lastFinalizedBlock int64 = -1
		lastFinalizedHash  string
	)
	if reorged && reorgAnchor != nil && reorgAnchor.Hash != "" && reorgAnchor.Number < fromBlock {
		// Carry the walkback-verified common ancestor into the replay read so a
		// subsequent reorg replacing that ancestor cannot commit an unconnected suffix.
		prevBlockNum = reorgAnchor.Number
		prevBlockHash = reorgAnchor.Hash
		prevBlockValid = true
	} else if !reorged && state.CursorHash != "" && state.cursorHashBlock() < fromBlock {
		prevBlockNum = state.cursorHashBlock()
		prevBlockHash = state.CursorHash
		prevBlockValid = true
	} else if reorged && fromBlock > 0 {
		if ph := snapPin(fromBlock - 1); ph != "" {
			prevBlockNum = fromBlock - 1
			prevBlockHash = ph
			prevBlockValid = true
		}
	}

	// Stop fetching early if we already made forward progress and either the
	// lock lease or outer request/failsafe deadline is nearing expiry, so we
	// commit cleanly under a valid fence and let the next poll continue from
	// lastDelivered + 1.
	softStop := computeVirtualFilterSoftStop(ctx, lockDeadline, n.virtualFilterLockTtlDuration())

	unfinHdrCtx := withVirtualFilterReadScope(ctx, vfReadScope{
		useUpstream:   vfEffectiveSelector(ctx, req),
		skipCacheRead: true,
	})
	var maxHdrDur time.Duration
	for b := fromBlock; b <= endBlock; b++ {
		havePrefix := lastDelivered >= fromBlock
		if havePrefix {
			rem := time.Until(softStop)
			needed := maxHdrDur
			if snapPin(b) == "" {
				// Leave room for the post-read canonicalBlockHash check on an
				// unpinned tail block as well as this iteration's header fetch.
				needed += maxHdrDur
			}
			if rem <= 0 || (needed > 0 && rem < needed) {
				break
			}
		}
		if h := snapPin(b); h != "" {
			if prevBlockValid && prevBlockNum < b && prevBlockHash != "" {
				if prevPin := snapPin(prevBlockNum); prevPin != "" {
					if !strings.EqualFold(prevPin, prevBlockHash) {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, errVirtualFilterBranchMismatch
					}
				} else {
					// Boundary between an unpinned preceding real block (even
					// across confirmed null rounds) and a pinned block b: verify
					// the pinned block's actual header parentHash matches
					// prevBlockHash so an old-branch header can never stitch to
					// a canonical pin.
					hdrCtx := unfinHdrCtx
					var hdrCancel context.CancelFunc
					if havePrefix {
						hdrCtx, hdrCancel = context.WithDeadline(unfinHdrCtx, softStop)
					}
					hdrStart := time.Now()
					hdrHash, parentHash, hdrResp, herr := n.fetchBlockHeaderByNumber(hdrCtx, req, b)
					hdrDur := time.Since(hdrStart)
					hdrDeadlineHit := hdrCtx.Err() != nil
					if hdrCancel != nil {
						hdrCancel()
					}
					if hdrResp != nil {
						hdrResp.Release()
					}
					if herr != nil {
						if havePrefix && ((hdrDeadlineHit && ctx.Err() == nil) || isVirtualFilterLocalRateLimitError(herr)) {
							break
						}
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, herr
					}
					if hdrDur > maxHdrDur {
						maxHdrDur = hdrDur
					}
					if hdrHash == "" || !strings.EqualFold(hdrHash, h) || parentHash == "" || !strings.EqualFold(parentHash, prevBlockHash) {
						n.countVirtualFilter(method, vfOutcomeError)
						return nil, errVirtualFilterBranchMismatch
					}
				}
			}
			hashes = append(hashes, h)
			if b > finalizedBlock {
				deliveredCheckpoints = append(deliveredCheckpoints, virtualFilterCheckpoint{Number: b, Hash: h})
			} else {
				lastFinalizedBlock = b
				lastFinalizedHash = h
			}
			lastDelivered = b
			lastRealBlock = b
			lastRealHash = h
			prevBlockNum = b
			prevBlockHash = h
			prevBlockValid = true
			continue
		}
		// Always bypass cache for unpinned eth_getBlockByNumber reads so
		// pre-finality unfinalized cache policies or lagging replicas cannot
		// serve stale old-branch headers for finalized or unfinalized heights.
		hdrCtx := unfinHdrCtx
		var hdrCancel context.CancelFunc
		if havePrefix {
			hdrCtx, hdrCancel = context.WithDeadline(unfinHdrCtx, softStop)
		}
		hdrStart := time.Now()
		h, parentHash, subResp, err := n.fetchBlockHeaderByNumber(hdrCtx, req, b)
		hdrDur := time.Since(hdrStart)
		hdrDeadlineHit := hdrCtx.Err() != nil
		if hdrCancel != nil {
			hdrCancel()
		}
		if err != nil {
			if subResp != nil {
				subResp.Release()
			}
			if isConfirmedPermanentBlockGap(err) {
				// Confirmed permanent chain gap (e.g. Filecoin null round): advance
				// scanned cursor while preserving prevBlockNum/prevBlockHash so the
				// next real block's parentHash is still verified across the gap.
				lastDelivered = b
				if b > finalizedBlock {
					scannedNulls = append(scannedNulls, b)
				}
				continue
			}
			if havePrefix && ((hdrDeadlineHit && ctx.Err() == nil) || isVirtualFilterLocalRateLimitError(err)) {
				break
			}
			if lastSubResp != nil {
				lastSubResp.Release()
				lastSubResp = nil
			}
			// Never advance cursor on transient fetch failure.
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, err
		}
		if hdrDur > maxHdrDur {
			maxHdrDur = hdrDur
		}
		if subResp != nil {
			if !subResp.FromCache() {
				allFromCache = false
				if lastUpstreamSubResp != nil {
					lastUpstreamSubResp.Release()
				}
				lastUpstreamSubResp = subResp
			} else {
				if lastSubResp != nil {
					lastSubResp.Release()
				}
				lastSubResp = subResp
			}
		}
		if h == "" {
			// Block not available yet: stop cleanly before it so no block is skipped.
			break
		}
		// Reject fetched headers that do not connect to the preceding real block on
		// the same branch (including across confirmed Filecoin null rounds).
		if prevBlockValid && prevBlockNum < b && prevBlockHash != "" && parentHash != "" && !strings.EqualFold(parentHash, prevBlockHash) {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, errVirtualFilterBranchMismatch
		}
		hashes = append(hashes, h)
		if b > finalizedBlock {
			deliveredCheckpoints = append(deliveredCheckpoints, virtualFilterCheckpoint{Number: b, Hash: h})
		} else {
			lastFinalizedBlock = b
			lastFinalizedHash = h
		}
		lastDelivered = b
		lastRealBlock = b
		lastRealHash = h
		prevBlockNum = b
		prevBlockHash = h
		prevBlockValid = true
	}

	if lastDelivered < fromBlock && (!reorged || endBlock >= fromBlock) {
		if touched, terr := n.renewVirtualFilterTTL(ctx, filterID); terr != nil {
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, terr
		} else if !touched {
			n.countVirtualFilter(method, vfOutcomeNotFound)
			return nil, common.NewErrFilterNotFound(filterID)
		}
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
		return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
	}

	// Post-read branch verification for unfinalized blocks: confirm no mid-poll
	// reorg invalidated any delivered unfinalized block or the last real
	// checkpoint (including when trailing heights were confirmed null rounds).
	if lastDelivered >= fromBlock {
		for _, cp := range deliveredCheckpoints {
			if post := n.pinnedBlockHash(ctx, req, cp.Number); post != "" && !strings.EqualFold(post, cp.Hash) {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, errVirtualFilterBranchMismatch
			}
		}
		if lastRealBlock > finalizedBlock && lastRealHash != "" {
			postEndHash, herr := n.canonicalBlockHash(ctx, req, lastRealBlock)
			if herr != nil {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, herr
			}
			if postEndHash == "" || !strings.EqualFold(postEndHash, lastRealHash) {
				n.countVirtualFilter(method, vfOutcomeError)
				return nil, errVirtualFilterBranchMismatch
			}
		}
	}

	if reorged {
		state.History = trimFilterHistoryBefore(state.History, fromBlock)
		state.ScannedNullRounds = trimNullRoundsBefore(state.ScannedNullRounds, fromBlock)
	}
	if lastDelivered < fromBlock {
		// Rare chain-shrink reorg where endBlock < fromBlock.
		lastDelivered = endBlock
		lastRealBlock = endBlock
		lastRealHash = n.pinnedBlockHash(ctx, req, endBlock)
	} else {
		if lastDelivered > finalizedBlock && lastRealBlock >= fromBlock && lastRealBlock < lastDelivered {
			// Keep trailing unfinalized null rounds outside the committed cursor
			// whenever at least one real block was delivered in this poll, so a
			// reorg that fills a trailing null round without replacing the
			// preceding real block can never be skipped.
			lastDelivered = lastRealBlock
		}
		if state.FirstDelivered == nil || fromBlock < *state.FirstDelivered {
			fd := fromBlock
			state.FirstDelivered = &fd
		}
	}
	if len(hashes) > 0 || lastDelivered <= finalizedBlock {
		state.ScannedNullRounds = nil
	} else {
		state.ScannedNullRounds = mergeScannedNullRounds(state.ScannedNullRounds, scannedNulls, finalizedBlock, lastDelivered)
	}
	// Record intermediate delivered unfinalized block checkpoints for reorg walkback.
	// When entering the unfinalized range with no earlier checkpoint in History,
	// also retain the verified finalized boundary predecessor so a shallow reorg
	// on F+1 never unwinds into finalized heights or invalidates the filter.
	maxHist := n.virtualFiltersMaxHistory()
	if len(deliveredCheckpoints) > 0 {
		firstUnfin := deliveredCheckpoints[0].Number
		if firstUnfin > finalizedBlock && finalizedBlock >= 0 && highestCheckpointBefore(state.History, firstUnfin) < finalizedBlock {
			if lastFinalizedBlock >= 0 && lastFinalizedHash != "" && lastFinalizedBlock < firstUnfin {
				state.History = upsertFilterCheckpoint(state.History, lastFinalizedBlock, lastFinalizedHash, maxHist)
			} else {
				bFloor := int64(0)
				if state.FirstDelivered != nil && *state.FirstDelivered > bFloor {
					bFloor = *state.FirstDelivered
				}
				bCP, berr := n.resolveFinalizedBoundaryCheckpoint(ctx, req, finalizedBlock, bFloor)
				if berr != nil {
					n.countVirtualFilter(method, vfOutcomeError)
					return nil, berr
				}
				if bCP != nil && bCP.Number < firstUnfin {
					state.History = upsertFilterCheckpoint(state.History, bCP.Number, bCP.Hash, maxHist)
				}
			}
		}
		for _, cp := range deliveredCheckpoints {
			if cp.Number > finalizedBlock && cp.Hash != "" {
				state.History = upsertFilterCheckpoint(state.History, cp.Number, cp.Hash, maxHist)
			}
		}
	}
	state.CursorBlock = lastDelivered
	if targetReplayUntil > lastDelivered {
		state.ReorgReplayUntil = targetReplayUntil
	} else {
		state.ReorgReplayUntil = 0
	}
	if lastRealBlock > finalizedBlock && lastRealHash != "" {
		state.CursorHash = lastRealHash
		if lastRealBlock != lastDelivered {
			cb := lastRealBlock
			state.CursorHashBlock = &cb
		} else {
			state.CursorHashBlock = nil
		}
		state.History = upsertFilterCheckpoint(state.History, lastRealBlock, lastRealHash, maxHist)
	} else {
		state.CursorHash = ""
		state.CursorHashBlock = nil
	}

	if err := n.commitVirtualFilterState(ctx, filterID, rawLoaded, state, lock); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	servedFromCache := (lastSubResp == nil && lastUpstreamSubResp == nil) || (allFromCache && lastSubResp != nil)
	switch {
	case reorged:
		n.countVirtualFilter(method, vfOutcomeReorgReplay)
	case len(hashes) == 0:
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
	case servedFromCache:
		n.countVirtualFilter(method, vfOutcomeCacheHit)
	default:
		n.countVirtualFilter(method, vfOutcomeUpstreamHit)
	}
	respSource := lastSubResp
	if !servedFromCache {
		respSource = lastUpstreamSubResp
	}
	return buildVirtualFilterResponse(req, hashes, common.SourceFilter, respSource)
}

// virtualFilterTracker returns the ChainTracker exclusively scoped to req's
// UseUpstream selector: the network-wide tracker when no selector is set, or
// the selector's dedicated group tracker when it forms a tracked lane. For
// ad-hoc selectors without a dedicated lane (single upstream or compound
// expressions), it returns nil so pin fast paths never leak hashes from
// outside the selected upstream group.
func (n *Network) virtualFilterTracker(ctx context.Context, req *common.NormalizedRequest) *evm.ChainTracker {
	sel := vfEffectiveSelector(ctx, req)
	if sel == "" {
		return n.chainTracker
	}
	if l := n.laneFor(sel); l != nil {
		return n.trackerOf(l)
	}
	return nil
}

// virtualFilterHead returns the block height, optional canonical hash, and
// finalized height to serve virtual filter polls against, scoped to req's
// effective UseUpstream selector and underlying readMethod (matching requestHead).
// When FollowCacheHead is enabled on an unscoped request and a fresh head-aware
// cache connector is present, the target head is clamped to the cache's newest
// block so steady-state polls stay inside the cache's live window instead of
// overshooting into external upstreams.
//
// Demand is signaled asynchronously via MarkRead() rather than LatestRead() so
// an empty poll after an idle period never blocks on a synchronous upstream head
// fetch when a tracked head or fresh cache head is already available.
func (n *Network) virtualFilterHead(ctx context.Context, req *common.NormalizedRequest, readMethod string) (int64, string, int64, error) {
	sel := vfEffectiveSelector(ctx, req)
	s := tipScope{sel: sel, excluded: n.nonServers(ctx, readMethod)}
	if t := n.laneTracker(sel); t != nil {
		t.MarkRead()
	}

	h := n.headFor(s)
	target := h.Latest
	var targetHash string
	dedicatedTracker := n.virtualFilterTracker(ctx, req)
	if sel != "" && dedicatedTracker == nil {
		// Ad-hoc selector without a dedicated lane tracker: only trust
		// headFor's Latest when voters in this selector actually reported a
		// head (otherwise viewHead leaves the network-wide view head uncapped),
		// and never borrow hashes from the global tracker.
		if n.likelyHolders(s) <= 0 {
			target = 0
		}
	} else if target > 0 && len(s.excluded) == 0 && h.LatestHash != ([32]byte{}) {
		targetHash = "0x" + hex.EncodeToString(h.LatestHash[:])
	}
	finalized := h.Finalized

	if s.sel == "" && !vfForceSkipCache(ctx) && len(s.excluded) == 0 && n.virtualFiltersFollowCacheHead() && n.cacheHead != nil {
		if cacheNum, fresh := n.cacheHead.FreshHead(); fresh && cacheNum > 0 {
			if target <= 0 || cacheNum < target {
				target = cacheNum
				targetHash = n.pinnedBlockHash(ctx, req, target)
			}
		}
	}

	if target <= 0 {
		// Cold-start fallback when no upstream or cache head has been observed yet.
		num, err := n.fetchBlockNumberFallback(ctx, req)
		if err != nil {
			return 0, "", finalized, err
		}
		target = num
		targetHash = n.pinnedBlockHash(ctx, req, target)
	}

	if target <= 0 {
		return 0, "", finalized, errors.New("network head block is not yet available")
	}
	if finalized > target {
		finalized = target
	}
	return target, targetHash, finalized, nil
}

// resolveFilterTargetHead returns the effective upper block height for polling
// state, enforcing numeric ToBlockLimit as well as dynamic "finalized" and
// "safe" upper bounds so filters never deliver blocks past their configured
// upper tag.
func (n *Network) resolveFilterTargetHead(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
) (int64, string, int64, error) {
	readMethod := "eth_getLogs"
	if state.Kind == virtualFilterKindBlocks {
		readMethod = "eth_getBlockByNumber"
	}
	targetHead, targetHash, finalizedBlock, err := n.virtualFilterHead(ctx, req, readMethod)
	if err != nil {
		return 0, "", 0, err
	}

	switch {
	case strings.EqualFold(state.ToBlock, "finalized"):
		fin, ferr := n.resolveFinalizedBlock(ctx, req, finalizedBlock)
		if ferr != nil {
			return 0, "", finalizedBlock, ferr
		}
		if fin < targetHead {
			targetHead = fin
		}
		if fin > finalizedBlock {
			finalizedBlock = fin
		}
		if finalizedBlock > targetHead {
			finalizedBlock = targetHead
		}
		targetHash = ""
	case strings.EqualFold(state.ToBlock, "safe"):
		safeNum, safeHash, serr := n.fetchBlockHeaderByTag(ctx, req, "safe")
		if serr != nil {
			return 0, "", finalizedBlock, serr
		}
		if n.safeBlockSourceSelector() != "" {
			// Operator-configured safeBlockSource is authoritative for both
			// safe height and branch hash.
			targetHead = safeNum
			targetHash = safeHash
			if finalizedBlock > targetHead {
				finalizedBlock = targetHead
			}
		} else if safeNum < targetHead {
			targetHead = safeNum
			if safeHash != "" {
				targetHash = safeHash
			} else {
				targetHash = n.pinnedBlockHash(ctx, req, targetHead)
			}
		} else if safeNum == targetHead && safeHash != "" {
			targetHash = safeHash
		}
	case state.ToBlockLimit != nil && targetHead > *state.ToBlockLimit:
		targetHead = *state.ToBlockLimit
		targetHash = n.pinnedBlockHash(ctx, req, targetHead)
	}

	return targetHead, targetHash, finalizedBlock, nil
}

func (n *Network) resolveFinalizedBlock(ctx context.Context, req *common.NormalizedRequest, knownFinalized int64) (int64, error) {
	if knownFinalized > 0 {
		return knownFinalized, nil
	}
	sel := vfEffectiveSelector(ctx, req)
	n.refreshFinalized(ctx, sel)
	if h := n.headFor(tipScope{sel: sel}); h != nil && h.Finalized > 0 {
		return h.Finalized, nil
	}
	num, _, err := n.fetchBlockHeaderByTag(ctx, req, "finalized")
	return num, err
}

func (n *Network) pinnedBlockHash(ctx context.Context, req *common.NormalizedRequest, blockNum int64) string {
	if blockNum < 0 {
		return ""
	}
	t := n.virtualFilterTracker(ctx, req)
	if t == nil {
		return ""
	}
	c, pinned := t.View().PinAt(uint64(blockNum))
	if !pinned || c.Hash == ([32]byte{}) {
		return ""
	}
	return "0x" + hex.EncodeToString(c.Hash[:])
}

// isCursorConfirmedUnchanged reports whether a stored cursor hash still matches
// the canonical chain. A non-empty CursorHash is ALWAYS checked even if
// CursorBlock <= finalizedBlock, because CursorHash was recorded while that
// block was unfinalized and a reorg could have replaced it before finality.
// Already-finalized cursors store CursorHash == "" and take the O(1) fast path.
// firstFilledTrailingNullRound re-checks any scanned unfinalized null rounds
// tracked in ScannedNullRounds (independent of CursorHash, e.g. when a filter
// starts on a null round or follows a finalized predecessor) as well as
// (CursorHashBlock .. state.CursorBlock]. If a reorg filled any of those epochs
// with a real block, it returns that first filled height and true so the filter
// rewinds instead of permanently skipping it.
func (n *Network) firstFilledTrailingNullRound(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
) (int64, bool, error) {
	if state == nil {
		return 0, false, nil
	}
	checkGap := func(g int64) (bool, error) {
		if ph := n.pinnedBlockHash(ctx, req, g); ph != "" {
			return true, nil
		}
		gh, gerr := n.canonicalBlockHash(ctx, req, g)
		if gerr != nil {
			if isConfirmedPermanentBlockGap(gerr) {
				return false, nil
			}
			return false, gerr
		}
		return gh != "", nil
	}
	var checked map[int64]struct{}
	for _, g := range state.ScannedNullRounds {
		if g < 0 || g > state.CursorBlock {
			continue
		}
		filled, err := checkGap(g)
		if err != nil {
			return 0, false, err
		}
		if filled {
			return g, true, nil
		}
		if checked == nil {
			checked = make(map[int64]struct{}, len(state.ScannedNullRounds))
		}
		checked[g] = struct{}{}
	}
	if state.CursorHash != "" && state.CursorHashBlock != nil {
		hashBlock := *state.CursorHashBlock
		for g := hashBlock + 1; g <= state.CursorBlock; g++ {
			if _, ok := checked[g]; ok {
				continue
			}
			filled, err := checkGap(g)
			if err != nil {
				return 0, false, err
			}
			if filled {
				return g, true, nil
			}
		}
	}
	return 0, false, nil
}

func (n *Network) isCursorConfirmedUnchanged(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
	targetHead int64,
	targetHash string,
	finalizedBlock int64,
) (bool, error) {
	hashBlock := state.cursorHashBlock()
	if hashBlock >= 0 && state.CursorHash != "" {
		var hashMatches bool
		if targetHead == hashBlock && targetHash != "" {
			hashMatches = strings.EqualFold(targetHash, state.CursorHash)
		} else if pinned := n.pinnedBlockHash(ctx, req, hashBlock); pinned != "" {
			hashMatches = strings.EqualFold(pinned, state.CursorHash)
		} else {
			curHash, err := n.canonicalBlockHash(ctx, req, hashBlock)
			if err != nil {
				if isConfirmedPermanentBlockGap(err) {
					// Previously delivered real block is now a null round: reorg occurred.
					return false, nil
				}
				return false, err
			}
			hashMatches = curHash == "" || strings.EqualFold(curHash, state.CursorHash)
		}
		if !hashMatches {
			return false, nil
		}
	}
	_, filled, err := n.firstFilledTrailingNullRound(ctx, req, state)
	if err != nil {
		return false, err
	}
	return !filled, nil
}

// resolveFilterStartBlock returns the next block number to deliver, whether a
// tip reorganization rewound the cursor, and (when walkback verified a
// surviving ancestor checkpoint) that verified ancestor so replay reads reject
// any branch that no longer descends from it. A non-empty CursorHash is
// verified even when finality has since advanced past CursorHashBlock, so a
// reorg that finalized before the next poll is still detected and retracted (or
// invalidated if no surviving checkpoint exists within the replay window).
// Scanned unfinalized null rounds are re-checked even when CursorHash is empty.
func (n *Network) resolveFilterStartBlock(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
	finalizedBlock int64,
) (int64, bool, *virtualFilterCheckpoint, error) {
	nextBlock := state.CursorBlock + 1
	hashBlock := state.cursorHashBlock()
	if hashBlock < 0 || state.CursorHash == "" {
		if filledHeight, filled, ferr := n.firstFilledTrailingNullRound(ctx, req, state); ferr != nil {
			return 0, false, nil, ferr
		} else if filled {
			return filledHeight, true, nil, nil
		}
		return nextBlock, false, nil, nil
	}

	curHash, err := n.canonicalBlockHash(ctx, req, hashBlock)
	if err != nil {
		if !isConfirmedPermanentBlockGap(err) {
			return 0, false, nil, err
		}
		// Previously real block became a null round on the canonical chain: treat
		// as a reorg mismatch so retractions and walkback run cleanly.
		curHash = "null-round"
	}
	if curHash == "" || strings.EqualFold(curHash, state.CursorHash) {
		if filledHeight, filled, ferr := n.firstFilledTrailingNullRound(ctx, req, state); ferr != nil {
			return 0, false, nil, ferr
		} else if filled {
			var anc *virtualFilterCheckpoint
			if hashBlock < filledHeight {
				anc = &virtualFilterCheckpoint{Number: hashBlock, Hash: state.CursorHash}
			}
			return filledHeight, true, anc, nil
		}
		return nextBlock, false, nil, nil
	}

	// If this filter has not yet delivered any block (for example, an
	// eth_newBlockFilter or default eth_newFilter whose unfinalized creation
	// tip was replaced before its first poll), nothing from the orphaned tip
	// was ever emitted. Re-anchor at the replacement block at hashBlock
	// rather than requiring an earlier surviving checkpoint.
	if state.FirstDelivered == nil {
		return hashBlock, true, nil, nil
	}

	// Cursor block reorganized after delivery: find the highest surviving
	// ancestor in History. Do NOT clamp minFloor upward to finalizedBlock:
	// finality may have advanced on the replacement branch after the orphan
	// cursor was written, so walkback must check retained checkpoints even
	// below the current finalizedBlock.
	minFloor := hashBlock - int64(n.virtualFiltersReorgWindow())
	if minFloor < 0 {
		minFloor = 0
	}
	// Effective lower bound of blocks this filter could ever have delivered.
	var deliveryFloor *int64
	if state.FromBlockFloor != nil {
		v := *state.FromBlockFloor
		deliveryFloor = &v
	}
	if state.FirstDelivered != nil && (deliveryFloor == nil || *state.FirstDelivered > *deliveryFloor) {
		v := *state.FirstDelivered
		deliveryFloor = &v
	}
	if deliveryFloor != nil && *deliveryFloor > minFloor {
		minFloor = *deliveryFloor
	}

	for i := len(state.History) - 1; i >= 0; i-- {
		cp := state.History[i]
		if cp.Number >= hashBlock || cp.Hash == "" {
			continue
		}
		if cp.Number+1 < minFloor {
			continue
		}
		h, herr := n.canonicalBlockHash(ctx, req, cp.Number)
		if herr != nil {
			if isConfirmedPermanentBlockGap(herr) {
				continue
			}
			return 0, false, nil, herr
		}
		if h != "" && strings.EqualFold(h, cp.Hash) {
			return cp.Number + 1, true, &virtualFilterCheckpoint{Number: cp.Number, Hash: cp.Hash}, nil
		}
	}

	// No surviving checkpoint matched in retained History. Only allow replay
	// from minFloor when we can prove no block below minFloor could have been
	// delivered by this filter (genesis or the filter's own concrete/initial
	// delivery floor). Otherwise invalidate the filter rather than returning a
	// partial correction.
	if minFloor == 0 || (deliveryFloor != nil && minFloor <= *deliveryFloor) {
		return minFloor, true, nil, nil
	}
	return 0, false, nil, errVirtualFilterHistoryLost
}

func (n *Network) resolveFinalizedBoundaryCheckpoint(
	ctx context.Context,
	req *common.NormalizedRequest,
	finalizedBlock, floorBlock int64,
) (*virtualFilterCheckpoint, error) {
	if finalizedBlock < 0 {
		return nil, nil
	}
	if floorBlock < 0 {
		floorBlock = 0
	}
	// Walk back from finalizedBlock only across confirmed permanent gaps (null rounds).
	for b := finalizedBlock; b >= floorBlock; b-- {
		h, err := n.canonicalBlockHash(ctx, req, b)
		if err != nil {
			if isConfirmedPermanentBlockGap(err) {
				continue
			}
			return nil, err
		}
		if h != "" {
			return &virtualFilterCheckpoint{Number: b, Hash: h}, nil
		}
		break
	}
	return nil, nil
}

func highestCheckpointBefore(history []virtualFilterCheckpoint, blockNum int64) int64 {
	best := int64(-1)
	for _, cp := range history {
		if cp.Number < blockNum && cp.Hash != "" && cp.Number > best {
			best = cp.Number
		}
	}
	return best
}

func (n *Network) canonicalBlockHash(ctx context.Context, req *common.NormalizedRequest, blockNum int64) (string, error) {
	if h := n.pinnedBlockHash(ctx, req, blockNum); h != "" {
		return h, nil
	}
	hdrCtx := withVirtualFilterReadScope(ctx, vfReadScope{
		useUpstream:   vfEffectiveSelector(ctx, req),
		skipCacheRead: true,
	})
	h, _, subResp, err := n.fetchBlockHeaderByNumber(hdrCtx, req, blockNum)
	if subResp != nil {
		subResp.Release()
	}
	return h, err
}

func (n *Network) fetchBlockHeaderByNumber(ctx context.Context, parentReq *common.NormalizedRequest, blockNum int64) (string, string, *common.NormalizedResponse, error) {
	subResp, err := n.forwardVirtualFilterSubRequest(ctx, parentReq, "eth_getBlockByNumber", []interface{}{formatHexUint64(uint64(blockNum)), false})
	if err != nil {
		return "", "", nil, err
	}
	jrr, err := subResp.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		subResp.Release()
		if err != nil {
			return "", "", nil, err
		}
		return "", "", nil, errors.New("empty eth_getBlockByNumber response")
	}
	var buf bytes.Buffer
	if _, err := jrr.WriteResultTo(&buf, false); err != nil {
		subResp.Release()
		return "", "", nil, err
	}
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", "", subResp, nil
	}
	var hdr struct {
		Hash       string `json:"hash"`
		ParentHash string `json:"parentHash"`
	}
	if err := common.SonicCfg.Unmarshal(raw, &hdr); err != nil {
		subResp.Release()
		return "", "", nil, err
	}
	return strings.ToLower(strings.TrimSpace(hdr.Hash)), strings.ToLower(strings.TrimSpace(hdr.ParentHash)), subResp, nil
}

func (n *Network) fetchBlockHeaderByTag(ctx context.Context, parentReq *common.NormalizedRequest, tag string) (int64, string, error) {
	subResp, err := n.forwardVirtualFilterSubRequest(ctx, parentReq, "eth_getBlockByNumber", []interface{}{tag, false})
	if err != nil {
		return 0, "", err
	}
	defer subResp.Release()

	jrr, err := subResp.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		if err != nil {
			return 0, "", err
		}
		return 0, "", fmt.Errorf("empty eth_getBlockByNumber(%q) response", tag)
	}
	var buf bytes.Buffer
	if _, err := jrr.WriteResultTo(&buf, false); err != nil {
		return 0, "", err
	}
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, "", fmt.Errorf("block tag %q is not available on this network", tag)
	}
	var hdr struct {
		Number string `json:"number"`
		Hash   string `json:"hash"`
	}
	if err := common.SonicCfg.Unmarshal(raw, &hdr); err != nil {
		return 0, "", err
	}
	if strings.TrimSpace(hdr.Number) == "" {
		return 0, "", fmt.Errorf("block tag %q response missing block number", tag)
	}
	num, err := common.HexToInt64(hdr.Number)
	if err != nil {
		return 0, "", err
	}
	return num, strings.ToLower(strings.TrimSpace(hdr.Hash)), nil
}

func (n *Network) fetchBlockNumberFallback(ctx context.Context, parentReq *common.NormalizedRequest) (int64, error) {
	subResp, err := n.forwardVirtualFilterSubRequest(ctx, parentReq, "eth_blockNumber", []interface{}{})
	if err != nil {
		return 0, err
	}
	defer subResp.Release()

	jrr, err := subResp.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		if err != nil {
			return 0, err
		}
		return 0, errors.New("empty eth_blockNumber response")
	}
	var buf bytes.Buffer
	if _, err := jrr.WriteResultTo(&buf, false); err != nil {
		return 0, err
	}
	var hexNum string
	if err := common.SonicCfg.Unmarshal(bytes.TrimSpace(buf.Bytes()), &hexNum); err != nil {
		return 0, err
	}
	return common.HexToInt64(hexNum)
}

func (n *Network) forwardVirtualFilterSubRequest(
	ctx context.Context,
	parentReq *common.NormalizedRequest,
	method string,
	params []interface{},
) (*common.NormalizedResponse, error) {
	srq := common.NewJsonRpcRequest(method, params)
	if err := srq.SetID(util.RandomID()); err != nil {
		return nil, err
	}
	subReq := common.NewNormalizedRequestFromJsonRpcRequest(srq)
	if parentReq != nil {
		if dr := parentReq.Directives(); dr != nil {
			subReq.SetDirectives(dr.Clone())
		}
		// Deliberately leave ParentRequestId unset on first-level virtual filter
		// reads so eth_getLogs sub-requests enter the normal network split and
		// getLogsSplitOnError paths (only actual split child pieces set ParentRequestId).
		// Preserve full caller identity (User, ClientIP, agent_name, and verified
		// AuthStrategy) so consensus policy selection AND per-user / per-IP
		// eth_getLogs / eth_getBlockByNumber rate-limit budgets stay isolated per
		// caller rather than collapsing into a single shared bucket.
		subReq.CopyHttpContextFrom(parentReq)
	}
	if sc, ok := virtualFilterReadScopeFromContext(ctx); ok {
		if sc.useUpstream != "" || sc.skipCacheRead {
			dr := subReq.Directives().Clone()
			if sc.useUpstream != "" {
				dr.UseUpstream = sc.useUpstream
			}
			if sc.skipCacheRead {
				dr.SkipCacheRead = "true"
			}
			subReq.SetDirectives(dr)
		}
		if sc.evmBlockNumber > 0 {
			subReq.SetEvmBlockNumber(sc.evmBlockNumber)
		}
	}
	subReq.SetNetwork(n)

	var (
		resp *common.NormalizedResponse
		err  error
	)
	defer func() {
		// Roll vendor credit units accrued on every attempt (success or failure)
		// into the parent request's ExecState so costHeaders / WS cost frames
		// preserve upstream credit attribution without inflating X-ERPC-Billable.
		if parentReq != nil {
			parentReq.ExecState().RecordSubrequest(method, false, subReq.ExecState())
		}
	}()

	if n.architectureHandler != nil {
		var handled bool
		if handled, resp, err = n.architectureHandler.HandleProjectPreForward(ctx, n, subReq); handled {
			resp, err = n.architectureHandler.HandleNetworkPostForward(ctx, n, subReq, resp, err)
			return resp, err
		}
	}
	resp, err = n.Forward(ctx, subReq)
	if n.architectureHandler != nil {
		resp, err = n.architectureHandler.HandleNetworkPostForward(ctx, n, subReq, resp, err)
	}
	return resp, err
}

func (n *Network) loadVirtualFilterState(ctx context.Context, filterID, userId string) (*virtualFilterState, []byte, bool, error) {
	store := n.virtualFilterStore()
	if store == nil {
		return nil, nil, false, errors.New("virtual filter store is unavailable")
	}
	raw, err := store.GetValue(ctx, n.virtualFilterKey(filterID))
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	var st virtualFilterState
	if err := common.SonicCfg.Unmarshal(raw, &st); err != nil {
		return nil, nil, false, nil
	}
	if st.UserId != userId {
		return nil, nil, false, nil
	}
	return &st, raw, true, nil
}

func (n *Network) saveVirtualFilterState(ctx context.Context, filterID string, st *virtualFilterState) error {
	store := n.virtualFilterStore()
	if store == nil {
		return errors.New("virtual filter store is unavailable")
	}
	raw, err := common.SonicCfg.Marshal(st)
	if err != nil {
		return err
	}
	return store.SetValue(ctx, n.virtualFilterKey(filterID), raw, n.virtualFiltersTtl())
}

// commitVirtualFilterState atomically commits an updated filter state fenced by
// both the held distributed lock lease and the exact previously loaded record
// bytes. Each commit embeds a fresh random CommitId so a retried CAS after a
// lost storage reply is recognized as idempotent success while still fenced,
// whereas an actual conflicting write or expired lease is rejected without
// overwriting or resurrecting state.
func (n *Network) commitVirtualFilterState(
	ctx context.Context,
	filterID string,
	rawLoaded []byte,
	st *virtualFilterState,
	lock data.DistributedLock,
) error {
	store := n.virtualFilterStore()
	if store == nil {
		return errors.New("virtual filter store is unavailable")
	}
	commitID, err := generateVirtualFilterID()
	if err != nil {
		return err
	}
	st.Revision++
	st.CommitId = commitID
	st.TouchedAtMs = time.Now().UnixMilli()
	rawNew, err := common.SonicCfg.Marshal(st)
	if err != nil {
		return err
	}
	key := n.virtualFilterKey(filterID)
	swapped, err := store.CompareAndSetValue(ctx, key, rawLoaded, rawNew, n.virtualFiltersTtl(), lock)
	if err != nil {
		// If the storage reply was lost after our uniquely tagged CommitId
		// landed (including when the lock lease expired before a retry),
		// confirm whether rawNew is already persisted so we do not drop the
		// consumed delta while still rejecting any unapplied or conflicting write.
		if cur, gerr := store.GetValue(ctx, key); gerr == nil && bytes.Equal(cur, rawNew) {
			return nil
		}
		return err
	}
	if !swapped {
		// Distinguish concurrent uninstall from concurrent modification.
		if _, gerr := store.GetValue(ctx, key); gerr != nil && common.HasErrorCode(gerr, common.ErrCodeRecordNotFound) {
			return common.NewErrFilterNotFound(filterID)
		}
		return errors.New("virtual filter state modified concurrently; retry poll")
	}
	return nil
}

// invalidateVirtualFilterState atomically deletes a filter whose reorg history
// or retained log buffer cannot support a complete delta, fenced by both the
// held distributed lock lease and the exact snapshot loaded under lock. If the
// fence was lost or another replica already modified the filter, returns a
// retryable error without deleting the newer state.
func (n *Network) invalidateVirtualFilterState(
	ctx context.Context,
	filterID string,
	rawLoaded []byte,
	lock data.DistributedLock,
) error {
	const method = "eth_getFilterChanges"
	store := n.virtualFilterStore()
	if store == nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return errors.New("virtual filter store is unavailable")
	}
	deleted, err := store.CompareAndDeleteValue(ctx, n.virtualFilterKey(filterID), rawLoaded, lock)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return err
	}
	if !deleted {
		if _, gerr := store.GetValue(ctx, n.virtualFilterKey(filterID)); gerr != nil && common.HasErrorCode(gerr, common.ErrCodeRecordNotFound) {
			n.countVirtualFilter(method, vfOutcomeNotFound)
			return common.NewErrFilterNotFound(filterID)
		}
		n.countVirtualFilter(method, vfOutcomeError)
		return errors.New("virtual filter state modified concurrently; retry poll")
	}
	n.countVirtualFilter(method, vfOutcomeNotFound)
	return common.NewErrFilterNotFound(filterID)
}

func (n *Network) deleteVirtualFilterState(ctx context.Context, filterID string) error {
	store := n.virtualFilterStore()
	if store == nil {
		return errors.New("virtual filter store is unavailable")
	}
	return store.DeleteValue(ctx, n.virtualFilterKey(filterID))
}

// renewVirtualFilterTTL renews the filter's sliding idle TTL via an atomic
// expiry-only TouchValue operation (never rewriting the record bytes). Returns
// (false, nil) if the record already expired or was uninstalled.
func (n *Network) renewVirtualFilterTTL(ctx context.Context, filterID string) (bool, error) {
	ttl := n.virtualFiltersTtl()
	if ttl <= 0 {
		return true, nil
	}
	store := n.virtualFilterStore()
	if store == nil {
		return false, errors.New("virtual filter store is unavailable")
	}
	return store.TouchValue(ctx, n.virtualFilterKey(filterID), ttl)
}

// canonicalizeVirtualFilterCriteria validates obj with logfilter.ParseSubscribe
// and returns normalized, deduplicated address and topics criteria suitable for
// eth_getLogs. Any topic OR-list containing null (or empty) is normalized to a
// nil wildcard at that position, matching go-ethereum filter semantics.
func canonicalizeVirtualFilterCriteria(obj map[string]interface{}) (interface{}, []interface{}, error) {
	if _, err := logfilter.ParseSubscribe(obj); err != nil {
		return nil, nil, err
	}

	var canonAddr interface{}
	switch a := obj["address"].(type) {
	case nil:
	case string:
		canonAddr = strings.ToLower(strings.TrimSpace(a))
	case []interface{}:
		seen := make(map[string]struct{}, len(a))
		uniq := make([]interface{}, 0, len(a))
		for _, v := range a {
			s := strings.ToLower(strings.TrimSpace(v.(string)))
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			uniq = append(uniq, s)
		}
		if len(uniq) == 1 {
			canonAddr = uniq[0]
		} else if len(uniq) > 1 {
			canonAddr = uniq
		}
	}

	var canonTopics []interface{}
	if ts, ok := obj["topics"].([]interface{}); ok && len(ts) > 0 {
		canonTopics = make([]interface{}, len(ts))
		for i, pos := range ts {
			switch p := pos.(type) {
			case nil:
				canonTopics[i] = nil
			case string:
				canonTopics[i] = strings.ToLower(strings.TrimSpace(p))
			case []interface{}:
				wildcard := len(p) == 0
				seen := make(map[string]struct{}, len(p))
				uniq := make([]interface{}, 0, len(p))
				for _, v := range p {
					if v == nil {
						wildcard = true
						break
					}
					s := strings.ToLower(strings.TrimSpace(v.(string)))
					if _, dup := seen[s]; dup {
						continue
					}
					seen[s] = struct{}{}
					uniq = append(uniq, s)
				}
				switch {
				case wildcard:
					canonTopics[i] = nil
				case len(uniq) == 1:
					canonTopics[i] = uniq[0]
				default:
					canonTopics[i] = uniq
				}
			}
		}
	}

	return canonAddr, canonTopics, nil
}

// checkVirtualFilterLimits enforces the network's configured eth_getLogs
// address and topic0 OR-list caps using the same counting rules as
// architecture/evm/eth_getLogs.go:getLogsFilterCounts.
func (n *Network) checkVirtualFilterLimits(obj map[string]interface{}) error {
	if n.cfg == nil || n.cfg.Evm == nil {
		return nil
	}
	if maxAddrs := n.cfg.Evm.GetLogsMaxAllowedAddresses; maxAddrs > 0 {
		if addrs, ok := obj["address"].([]interface{}); ok && int64(len(addrs)) > maxAddrs {
			return common.NewErrGetLogsExceededMaxAllowedAddresses(int64(len(addrs)), maxAddrs)
		}
	}
	if maxTopics := n.cfg.Evm.GetLogsMaxAllowedTopics; maxTopics > 0 {
		var topicCount int64
		if tps, ok := obj["topics"].([]interface{}); ok && len(tps) > 0 {
			if t0arr, ok := tps[0].([]interface{}); ok {
				topicCount = int64(len(t0arr))
			} else if tps[0] != nil {
				topicCount = 1
			}
		}
		if topicCount > maxTopics {
			return common.NewErrGetLogsExceededMaxAllowedTopics(topicCount, maxTopics)
		}
	}
	return nil
}

func (n *Network) checkVirtualFilterLogsRange(
	ctx context.Context,
	req *common.NormalizedRequest,
	filterObj map[string]interface{},
	headNum, finalizedBlock int64,
	hasHead bool,
) error {
	if n.cfg == nil || n.cfg.Evm == nil || n.cfg.Evm.GetLogsMaxAllowedRange <= 0 {
		return nil
	}
	maxRange := n.cfg.Evm.GetLogsMaxAllowedRange
	fromNum, fromOK := n.resolveConcreteBlockForRangeCheck(ctx, req, filterObj["fromBlock"], headNum, finalizedBlock, hasHead)
	toNum, toOK := n.resolveConcreteBlockForRangeCheck(ctx, req, filterObj["toBlock"], headNum, finalizedBlock, hasHead)
	if !fromOK || !toOK || toNum < fromNum {
		return nil
	}
	if reqRange := toNum - fromNum + 1; reqRange > maxRange {
		return common.NewErrGetLogsExceededMaxAllowedRange(reqRange, maxRange)
	}
	return nil
}

func (n *Network) resolveConcreteBlockForRangeCheck(
	ctx context.Context,
	req *common.NormalizedRequest,
	raw interface{},
	headNum, finalizedBlock int64,
	hasHead bool,
) (int64, bool) {
	_, kind, num, err := parseFilterBlockParam(raw)
	if err != nil {
		return 0, false
	}
	switch kind {
	case blockParamConcrete:
		return num, true
	case blockParamEarliest:
		return 0, true
	case blockParamFinalized:
		if finalizedBlock > 0 {
			return finalizedBlock, true
		}
		if fin, ferr := n.resolveFinalizedBlock(ctx, req, finalizedBlock); ferr == nil && fin > 0 {
			return fin, true
		}
		return 0, false
	case blockParamSafe:
		if safeNum, _, serr := n.fetchBlockHeaderByTag(ctx, req, "safe"); serr == nil && safeNum >= 0 {
			return safeNum, true
		}
		return 0, false
	default:
		if hasHead && headNum >= 0 {
			return headNum, true
		}
		return 0, false
	}
}

type blockParamKind int

const (
	blockParamOmitted blockParamKind = iota
	blockParamLatest
	blockParamPending
	blockParamEarliest
	blockParamFinalized
	blockParamSafe
	blockParamConcrete
)

func isOpenEndedBlockTag(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s == "" || s == "latest" || s == "pending"
}

func parseFilterBlockParam(raw interface{}) (string, blockParamKind, int64, error) {
	if raw == nil {
		return "", blockParamOmitted, 0, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", blockParamOmitted, 0, fmt.Errorf("expected string block parameter, got %T", raw)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", blockParamOmitted, 0, nil
	}
	switch strings.ToLower(s) {
	case "latest":
		return "latest", blockParamLatest, 0, nil
	case "pending":
		return "pending", blockParamPending, 0, nil
	case "earliest":
		return "earliest", blockParamEarliest, 0, nil
	case "finalized":
		return "finalized", blockParamFinalized, 0, nil
	case "safe":
		return "safe", blockParamSafe, 0, nil
	}
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return "", blockParamOmitted, 0, fmt.Errorf("block number %q must be 0x-prefixed hex or block tag", s)
	}
	n, err := common.HexToInt64(s)
	if err != nil || n < 0 {
		return "", blockParamOmitted, 0, fmt.Errorf("invalid hex block number %q", s)
	}
	return formatHexUint64(uint64(n)), blockParamConcrete, n, nil
}

func parseFilterIDParam(method string, params []interface{}) (string, error) {
	if len(params) != 1 {
		return "", virtualFilterInvalidParams(fmt.Sprintf("%s requires exactly 1 filter ID parameter", method))
	}
	id, ok := params[0].(string)
	if !ok {
		return "", virtualFilterInvalidParams(fmt.Sprintf("%s filter ID must be a hex string", method))
	}
	id = strings.ToLower(strings.TrimSpace(id))
	if !strings.HasPrefix(id, "0x") || len(id) < 3 {
		return "", virtualFilterInvalidParams(fmt.Sprintf("%s filter ID must be a non-empty 0x-prefixed hex string", method))
	}
	return id, nil
}

func buildStoredLogsFilterObject(st *virtualFilterState) (map[string]interface{}, error) {
	obj := make(map[string]interface{}, 4)
	if st.FromBlock != "" {
		obj["fromBlock"] = st.FromBlock
	}
	if st.ToBlock != "" {
		obj["toBlock"] = st.ToBlock
	}
	if len(st.Address) > 0 {
		var addr interface{}
		if err := common.SonicCfg.Unmarshal(st.Address, &addr); err != nil {
			return nil, err
		}
		obj["address"] = addr
	}
	if len(st.Topics) > 0 {
		var topics interface{}
		if err := common.SonicCfg.Unmarshal(st.Topics, &topics); err != nil {
			return nil, err
		}
		obj["topics"] = topics
	}
	return obj, nil
}

// extractJSONArrayResult reads the JSON-RPC result array through WriteResultTo
// so both raw byte results and writer-backed results (such as auto-split merged
// eth_getLogs responses) are read completely and write errors are never masked.
func extractJSONArrayResult(ctx context.Context, resp *common.NormalizedResponse) ([]byte, error) {
	jrr, err := resp.JsonRpcResponse(ctx)
	if err != nil {
		return nil, err
	}
	if jrr == nil {
		return []byte("[]"), nil
	}
	var buf bytes.Buffer
	if _, err := jrr.WriteResultTo(&buf, false); err != nil {
		return nil, fmt.Errorf("failed to serialize eth_getLogs result: %w", err)
	}
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return []byte("[]"), nil
	}
	if raw[0] != '[' {
		return nil, fmt.Errorf("unexpected non-array result from eth_getLogs")
	}
	return raw, nil
}

func groupUnfinalizedLogsByBlock(rawLogs []byte, finalizedBlock int64) ([]virtualFilterDeliveredBlock, error) {
	trimmed := bytes.TrimSpace(rawLogs)
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return nil, nil
	}
	var rawItems []json.RawMessage
	if err := common.SonicCfg.Unmarshal(trimmed, &rawItems); err != nil {
		return nil, err
	}
	if len(rawItems) == 0 {
		return nil, nil
	}
	var blocks []virtualFilterDeliveredBlock
	byNum := make(map[int64]int)
	for _, item := range rawItems {
		var meta struct {
			BlockNumber string `json:"blockNumber"`
			BlockHash   string `json:"blockHash"`
		}
		if err := common.SonicCfg.Unmarshal(item, &meta); err != nil || meta.BlockNumber == "" {
			continue
		}
		bn, err := common.HexToInt64(meta.BlockNumber)
		if err != nil || bn <= finalizedBlock {
			continue
		}
		bh := strings.ToLower(strings.TrimSpace(meta.BlockHash))
		cp := make(json.RawMessage, len(item))
		copy(cp, item)
		if idx, ok := byNum[bn]; ok {
			blocks[idx].Logs = append(blocks[idx].Logs, cp)
			if blocks[idx].Hash == "" && bh != "" {
				blocks[idx].Hash = bh
			}
		} else {
			byNum[bn] = len(blocks)
			blocks = append(blocks, virtualFilterDeliveredBlock{
				Number: bn,
				Hash:   bh,
				Logs:   []json.RawMessage{cp},
			})
		}
	}
	return blocks, nil
}

func filterDeliveredBlocks(existing []virtualFilterDeliveredBlock, finalizedBlock int64, reorged bool, fromBlock int64) []virtualFilterDeliveredBlock {
	if len(existing) == 0 {
		return nil
	}
	out := make([]virtualFilterDeliveredBlock, 0, len(existing))
	for _, blk := range existing {
		if blk.Number <= finalizedBlock {
			continue
		}
		if reorged && blk.Number >= fromBlock {
			continue
		}
		out = append(out, blk)
	}
	return out
}

func mergeDeliveredBlocksBounded(
	retained, incoming []virtualFilterDeliveredBlock,
	maxBytes int,
) ([]virtualFilterDeliveredBlock, int64) {
	combined := make([]virtualFilterDeliveredBlock, 0, len(retained)+len(incoming))
	combined = append(combined, retained...)
	for _, inc := range incoming {
		if n := len(combined); n > 0 && combined[n-1].Number == inc.Number {
			combined[n-1].Logs = append(combined[n-1].Logs, inc.Logs...)
			if inc.Hash != "" {
				combined[n-1].Hash = inc.Hash
			}
			continue
		}
		combined = append(combined, inc)
	}
	if len(combined) == 0 || maxBytes <= 0 {
		return combined, 0
	}

	totalBytes := 0
	blockSizes := make([]int, len(combined))
	for i, blk := range combined {
		sz := 64 + len(blk.Hash)
		for _, l := range blk.Logs {
			sz += len(l) + 2
		}
		blockSizes[i] = sz
		totalBytes += sz
	}

	var droppedUpTo int64
	dropCount := 0
	for dropCount < len(combined) && totalBytes > maxBytes {
		totalBytes -= blockSizes[dropCount]
		if combined[dropCount].Number > droppedUpTo {
			droppedUpTo = combined[dropCount].Number
		}
		dropCount++
	}
	if dropCount == 0 {
		return combined, 0
	}
	if dropCount >= len(combined) {
		return nil, droppedUpTo
	}
	out := make([]virtualFilterDeliveredBlock, len(combined)-dropCount)
	copy(out, combined[dropCount:])
	return out, droppedUpTo
}

func collectRemovedLogsFromDelivered(delivered []virtualFilterDeliveredBlock, fromBlock int64) ([]json.RawMessage, error) {
	if len(delivered) == 0 {
		return nil, nil
	}
	var removed []json.RawMessage
	// Unwind orphaned blocks newest-to-oldest (matching go-ethereum reorg removal order).
	for i := len(delivered) - 1; i >= 0; i-- {
		blk := delivered[i]
		if blk.Number < fromBlock {
			continue
		}
		for j := len(blk.Logs) - 1; j >= 0; j-- {
			marked, err := markLogRemoved(blk.Logs[j])
			if err != nil {
				return nil, err
			}
			removed = append(removed, marked)
		}
	}
	return removed, nil
}

func markLogRemoved(rawLog json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := common.SonicCfg.Unmarshal(rawLog, &obj); err != nil {
		return nil, err
	}
	obj["removed"] = json.RawMessage("true")
	out, err := common.SonicCfg.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

func combineRemovedAndCanonicalLogs(removed []json.RawMessage, canonicalRaw []byte) ([]byte, error) {
	if len(removed) == 0 {
		return canonicalRaw, nil
	}
	var canonical []json.RawMessage
	trimmed := bytes.TrimSpace(canonicalRaw)
	if len(trimmed) > 2 && trimmed[0] == '[' {
		if err := common.SonicCfg.Unmarshal(trimmed, &canonical); err != nil {
			return nil, err
		}
	}
	all := make([]json.RawMessage, 0, len(removed)+len(canonical))
	all = append(all, removed...)
	all = append(all, canonical...)
	return common.SonicCfg.Marshal(all)
}

func concatJSONArrays(parts ...[]byte) ([]byte, error) {
	var all []json.RawMessage
	for _, p := range parts {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) <= 2 {
			continue
		}
		var elems []json.RawMessage
		if err := common.SonicCfg.Unmarshal(trimmed, &elems); err != nil {
			return nil, err
		}
		all = append(all, elems...)
	}
	if len(all) == 0 {
		return []byte("[]"), nil
	}
	return common.SonicCfg.Marshal(all)
}

// upsertFilterCheckpoint inserts or updates (blockNum, hash) in ascending
// height order without discarding higher checkpoints, keeping at most the
// newest maxEntries entries (aligned with the configured reorgWindow + 1).
func upsertFilterCheckpoint(history []virtualFilterCheckpoint, blockNum int64, hash string, maxEntries int) []virtualFilterCheckpoint {
	if hash == "" {
		return history
	}
	if maxEntries <= 0 {
		maxEntries = maxVirtualFilterHistory
	}
	idx := len(history)
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Number == blockNum {
			history[i].Hash = hash
			return history
		}
		if history[i].Number < blockNum {
			idx = i + 1
			break
		}
		idx = i
	}
	history = append(history, virtualFilterCheckpoint{})
	copy(history[idx+1:], history[idx:])
	history[idx] = virtualFilterCheckpoint{Number: blockNum, Hash: hash}
	if len(history) > maxEntries {
		history = append([]virtualFilterCheckpoint(nil), history[len(history)-maxEntries:]...)
	}
	return history
}

func trimFilterHistoryBefore(history []virtualFilterCheckpoint, fromBlock int64) []virtualFilterCheckpoint {
	out := history[:0]
	for _, cp := range history {
		if cp.Number < fromBlock {
			out = append(out, cp)
		}
	}
	return out
}

func highestUnfinalizedAncestor(history []virtualFilterCheckpoint, beforeBlock, finalizedBlock int64) (int64, string) {
	for i := len(history) - 1; i >= 0; i-- {
		cp := history[i]
		if cp.Number < beforeBlock && cp.Number > finalizedBlock && cp.Hash != "" {
			return cp.Number, cp.Hash
		}
	}
	return -1, ""
}

func isVirtualFilterLocalRateLimitError(err error) bool {
	return common.HasErrorCode(
		err,
		common.ErrCodeNetworkRateLimitRuleExceeded,
		common.ErrCodeProjectRateLimitRuleExceeded,
		common.ErrCodeAuthRateLimitRuleExceeded,
	)
}

func trimNullRoundsBefore(nulls []int64, fromBlock int64) []int64 {
	if len(nulls) == 0 {
		return nil
	}
	out := make([]int64, 0, len(nulls))
	for _, n := range nulls {
		if n < fromBlock {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mergeScannedNullRounds(existing, added []int64, finalizedBlock, maxBlock int64) []int64 {
	if len(existing) == 0 && len(added) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(existing)+len(added))
	out := make([]int64, 0, len(existing)+len(added))
	appendIfValid := func(h int64) {
		if h <= finalizedBlock || h > maxBlock {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	for _, h := range existing {
		appendIfValid(h)
	}
	for _, h := range added {
		appendIfValid(h)
	}
	if len(out) == 0 {
		return nil
	}
	// Keep ascending height order.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// isConfirmedPermanentBlockGap reports whether err represents a confirmed
// permanent chain gap (such as a Filecoin null round) across every tried
// upstream. Any transient failure on any upstream returns false so blocks are
// never skipped on partial outages.
func isConfirmedPermanentBlockGap(err error) bool {
	if err == nil {
		return false
	}
	if common.IsPermanentlyMissingData(err) {
		return true
	}
	var exh *common.ErrUpstreamsExhausted
	if errors.As(err, &exh) && exh != nil {
		if multi, ok := exh.GetCause().(interface{ Unwrap() []error }); ok {
			errs := multi.Unwrap()
			if len(errs) == 0 {
				return false
			}
			for _, sub := range errs {
				if !common.IsPermanentlyMissingData(sub) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func formatHexUint64(n uint64) string {
	return "0x" + strconv.FormatUint(n, 16)
}

func buildVirtualFilterResponse(
	req *common.NormalizedRequest,
	result interface{},
	fallbackSource string,
	subResp *common.NormalizedResponse,
) (*common.NormalizedResponse, error) {
	jrr, err := common.NewJsonRpcResponse(req.ID(), result, nil)
	if err != nil {
		return nil, err
	}
	nr := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	if subResp != nil {
		nr.WithSourceOf(subResp)
	} else {
		nr.SetSource(fallbackSource)
	}
	return nr, nil
}

func buildVirtualFilterRawResponse(
	req *common.NormalizedRequest,
	rawResult []byte,
	fallbackSource string,
	subResp *common.NormalizedResponse,
) (*common.NormalizedResponse, error) {
	idBytes, err := common.SonicCfg.Marshal(req.ID())
	if err != nil {
		return nil, err
	}
	jrr, err := common.NewJsonRpcResponseFromBytes(idBytes, rawResult, nil)
	if err != nil {
		return nil, err
	}
	nr := common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(jrr)
	if subResp != nil {
		nr.WithSourceOf(subResp)
	} else {
		nr.SetSource(fallbackSource)
	}
	return nr, nil
}
