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

	virtualFilterSchemaVersion = 1
	maxVirtualFilterHistory    = 16
	virtualFilterLockTtl       = 10 * time.Second
	virtualFilterLockWait      = 2 * time.Second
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

type virtualFilterState struct {
	Version int    `json:"v"`
	Kind    string `json:"k"`
	UserId  string `json:"u,omitempty"`

	// Stored eth_newFilter criteria (reused for eth_getFilterChanges and eth_getFilterLogs).
	Address   json.RawMessage `json:"a,omitempty"`
	Topics    json.RawMessage `json:"t,omitempty"`
	FromBlock string          `json:"fb,omitempty"`
	ToBlock   string          `json:"tb,omitempty"`

	// Concrete upper block bound when eth_newFilter named a numeric toBlock.
	ToBlockLimit *int64 `json:"tl,omitempty"`

	// CursorBlock is the highest block already delivered (-1 before block 0).
	CursorBlock int64 `json:"cb"`
	// CursorHash is the canonical block hash at CursorBlock (lowercase 0x hex),
	// empty before the first block or once finalized.
	CursorHash string `json:"ch,omitempty"`
	// History holds recent (Number, Hash) pairs (ascending) for common-ancestor
	// walkback when the tip reorganizes.
	History []virtualFilterCheckpoint `json:"hi,omitempty"`

	TouchedAtMs int64 `json:"ts"`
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

func (n *Network) virtualFilterKey(filterID string) string {
	return fmt.Sprintf("vfilter/v%d/%s/%s/%s", virtualFilterSchemaVersion, n.projectId, n.networkId, filterID)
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

	// Validate address and topics using go-ethereum-compatible rules.
	if _, err := logfilter.ParseSubscribe(obj); err != nil {
		n.countVirtualFilter(method, vfOutcomeInvalidParams)
		return nil, virtualFilterInvalidParams(err.Error())
	}
	if err := n.checkVirtualFilterLimits(obj); err != nil {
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

	var addrBytes, topicsBytes json.RawMessage
	if a, exists := obj["address"]; exists && a != nil {
		addrBytes, err = common.SonicCfg.Marshal(a)
		if err != nil {
			n.countVirtualFilter(method, vfOutcomeInvalidParams)
			return nil, virtualFilterInvalidParams("failed to encode address filter")
		}
	}
	if ts, exists := obj["topics"]; exists && ts != nil {
		topicsBytes, err = common.SonicCfg.Marshal(ts)
		if err != nil {
			n.countVirtualFilter(method, vfOutcomeInvalidParams)
			return nil, virtualFilterInvalidParams("failed to encode topics filter")
		}
	}

	headNum, headHash, finalizedBlock, err := n.virtualFilterHead(ctx, req)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	var cursorBlock int64
	var cursorHash string
	var history []virtualFilterCheckpoint
	switch fromKind {
	case blockParamConcrete:
		cursorBlock = fromNum - 1
	case blockParamEarliest:
		cursorBlock = -1
	case blockParamFinalized, blockParamSafe:
		start := finalizedBlock
		if start <= 0 || start > headNum {
			start = headNum
		}
		cursorBlock = start - 1
	default:
		// Omitted, "latest", or "pending": start watching from the next block.
		cursorBlock = headNum
		if headHash != "" && cursorBlock > finalizedBlock {
			cursorHash = headHash
			history = []virtualFilterCheckpoint{{Number: cursorBlock, Hash: cursorHash}}
		}
	}

	var toLimit *int64
	if toKind == blockParamConcrete {
		limit := toNum
		toLimit = &limit
	}

	filterID, err := generateVirtualFilterID()
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	state := &virtualFilterState{
		Version:      virtualFilterSchemaVersion,
		Kind:         virtualFilterKindLogs,
		UserId:       req.UserId(),
		Address:      addrBytes,
		Topics:       topicsBytes,
		FromBlock:    fromRaw,
		ToBlock:      toRaw,
		ToBlockLimit: toLimit,
		CursorBlock:  cursorBlock,
		CursorHash:   cursorHash,
		History:      history,
		TouchedAtMs:  time.Now().UnixMilli(),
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

	headNum, headHash, finalizedBlock, err := n.virtualFilterHead(ctx, req)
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
	if headHash != "" && headNum > finalizedBlock {
		cursorHash = headHash
		history = []virtualFilterCheckpoint{{Number: headNum, Hash: headHash}}
	}

	state := &virtualFilterState{
		Version:     virtualFilterSchemaVersion,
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

	state, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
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

	state, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil || state.Kind != virtualFilterKindLogs {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}

	n.maybeTouchVirtualFilter(ctx, filterID, state)

	filterObj, err := buildStoredLogsFilterObject(state)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	// If followCacheHead is active and toBlock is open-ended ("latest"/"pending"/omitted),
	// pin toBlock to the cache-clamped head so eth_getFilterLogs also hits the cache.
	if state.ToBlockLimit == nil && n.virtualFiltersFollowCacheHead() && n.cacheHead != nil {
		if headNum, _, _, herr := n.virtualFilterHead(ctx, req); herr == nil && headNum > 0 {
			hexHead := formatHexUint64(uint64(headNum))
			filterObj["toBlock"] = hexHead
			if state.FromBlock == "" || strings.EqualFold(state.FromBlock, "latest") || strings.EqualFold(state.FromBlock, "pending") {
				filterObj["fromBlock"] = hexHead
			}
		}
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

	// Fast lock-free read path: check whether any new block has arrived.
	state, found, err := n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}

	targetHead, targetHash, finalizedBlock, err := n.virtualFilterHead(ctx, req)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if state.ToBlockLimit != nil && targetHead > *state.ToBlockLimit {
		targetHead = *state.ToBlockLimit
		targetHash = ""
	}

	// Empty-poll fast path: zero locks, zero downstream calls, lazy TTL renewal.
	if targetHead <= state.CursorBlock {
		n.maybeTouchVirtualFilter(ctx, filterID, state)
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
		return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
	}

	// New blocks exist: serialize concurrent polls on the same filter ID.
	store := n.virtualFilterStore()
	if store == nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, errors.New("virtual filter store is unavailable")
	}
	lock, err := store.LockKey(ctx, n.virtualFilterKey(filterID), virtualFilterLockTtl, virtualFilterLockWait)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, fmt.Errorf("failed to acquire virtual filter lock: %w", err)
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = lock.Unlock(unlockCtx)
	}()

	// Re-read under lock in case another replica already advanced or uninstalled this filter.
	state, found, err = n.loadVirtualFilterState(ctx, filterID, req.UserId())
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	if !found || state == nil {
		n.countVirtualFilter(method, vfOutcomeNotFound)
		return nil, common.NewErrFilterNotFound(filterID)
	}
	if state.ToBlockLimit != nil && targetHead > *state.ToBlockLimit {
		targetHead = *state.ToBlockLimit
		targetHash = ""
	}
	if targetHead <= state.CursorBlock {
		n.maybeTouchVirtualFilter(ctx, filterID, state)
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
		return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
	}

	fromBlock, reorged, err := n.resolveFilterStartBlock(ctx, req, state, finalizedBlock)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	endBlock := targetHead
	if maxSpan := n.virtualFiltersMaxBlockSpan(); maxSpan > 0 && endBlock-fromBlock+1 > maxSpan {
		endBlock = fromBlock + maxSpan - 1
	}

	switch state.Kind {
	case virtualFilterKindLogs:
		return n.advanceLogsFilter(ctx, req, filterID, state, fromBlock, endBlock, targetHead, targetHash, finalizedBlock, reorged)
	case virtualFilterKindBlocks:
		return n.advanceBlocksFilter(ctx, req, filterID, state, fromBlock, endBlock, finalizedBlock, reorged)
	default:
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, fmt.Errorf("unknown virtual filter kind %q", state.Kind)
	}
}

func (n *Network) advanceLogsFilter(
	ctx context.Context,
	req *common.NormalizedRequest,
	filterID string,
	state *virtualFilterState,
	fromBlock, endBlock, targetHead int64,
	targetHash string,
	finalizedBlock int64,
	reorged bool,
) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterChanges"

	filterObj, err := buildStoredLogsFilterObject(state)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	filterObj["fromBlock"] = formatHexUint64(uint64(fromBlock))
	filterObj["toBlock"] = formatHexUint64(uint64(endBlock))

	subResp, err := n.forwardVirtualFilterSubRequest(ctx, req, "eth_getLogs", []interface{}{filterObj})
	if err != nil {
		// Cursor is NOT advanced on failure, so client retry never loses logs.
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}
	defer subResp.Release()

	rawLogs, err := extractJSONArrayResult(ctx, subResp)
	if err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	// Capture canonical hash at endBlock only while unfinalized (finalized blocks cannot reorg).
	var endHash string
	if endBlock > finalizedBlock {
		endHash = n.resolveBlockHashForCursor(ctx, req, endBlock, targetHead, targetHash, rawLogs)
	}

	state.CursorBlock = endBlock
	state.CursorHash = endHash
	if reorged {
		state.History = trimFilterHistoryBefore(state.History, fromBlock)
	}
	if endHash != "" {
		state.History = appendFilterCheckpoint(state.History, endBlock, endHash)
	}
	state.TouchedAtMs = time.Now().UnixMilli()

	if err := n.saveVirtualFilterState(ctx, filterID, state); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	switch {
	case reorged:
		n.countVirtualFilter(method, vfOutcomeReorgReplay)
	case subResp.FromCache():
		n.countVirtualFilter(method, vfOutcomeCacheHit)
	default:
		n.countVirtualFilter(method, vfOutcomeUpstreamHit)
	}
	return buildVirtualFilterRawResponse(req, rawLogs, common.SourceFilter, subResp)
}

func (n *Network) advanceBlocksFilter(
	ctx context.Context,
	req *common.NormalizedRequest,
	filterID string,
	state *virtualFilterState,
	fromBlock, endBlock int64,
	finalizedBlock int64,
	reorged bool,
) (*common.NormalizedResponse, error) {
	const method = "eth_getFilterChanges"

	hashes := make([]string, 0, endBlock-fromBlock+1)
	var lastDelivered int64 = fromBlock - 1
	var lastHash string
	var lastSubResp *common.NormalizedResponse
	allFromCache := true

	defer func() {
		if lastSubResp != nil {
			lastSubResp.Release()
		}
	}()

	for b := fromBlock; b <= endBlock; b++ {
		if h := n.pinnedBlockHash(b); h != "" {
			hashes = append(hashes, h)
			lastDelivered = b
			lastHash = h
			continue
		}
		h, subResp, err := n.fetchBlockHashByNumber(ctx, req, b)
		if err != nil {
			if lastSubResp != nil {
				lastSubResp.Release()
				lastSubResp = nil
			}
			// Never advance cursor on fetch failure.
			n.countVirtualFilter(method, vfOutcomeError)
			return nil, err
		}
		if subResp != nil {
			if !subResp.FromCache() {
				allFromCache = false
			}
			if lastSubResp != nil {
				lastSubResp.Release()
			}
			lastSubResp = subResp
		}
		if h == "" {
			// Block not available yet: stop cleanly before it so no block is skipped.
			break
		}
		hashes = append(hashes, h)
		lastDelivered = b
		lastHash = h
	}

	if len(hashes) == 0 {
		n.maybeTouchVirtualFilter(ctx, filterID, state)
		n.countVirtualFilter(method, vfOutcomeEmptyPoll)
		return buildVirtualFilterRawResponse(req, []byte("[]"), common.SourceFilter, nil)
	}

	if reorged {
		state.History = trimFilterHistoryBefore(state.History, fromBlock)
	}
	state.CursorBlock = lastDelivered
	if lastDelivered > finalizedBlock && lastHash != "" {
		state.CursorHash = lastHash
		state.History = appendFilterCheckpoint(state.History, lastDelivered, lastHash)
	} else {
		state.CursorHash = ""
	}
	state.TouchedAtMs = time.Now().UnixMilli()

	if err := n.saveVirtualFilterState(ctx, filterID, state); err != nil {
		n.countVirtualFilter(method, vfOutcomeError)
		return nil, err
	}

	switch {
	case reorged:
		n.countVirtualFilter(method, vfOutcomeReorgReplay)
	case lastSubResp == nil || allFromCache:
		n.countVirtualFilter(method, vfOutcomeCacheHit)
	default:
		n.countVirtualFilter(method, vfOutcomeUpstreamHit)
	}
	return buildVirtualFilterResponse(req, hashes, common.SourceFilter, lastSubResp)
}

// virtualFilterHead returns the block height, optional canonical hash, and
// finalized height to serve virtual filter polls against. When FollowCacheHead
// is enabled and a fresh head-aware cache connector is present, the target head
// is clamped to the cache's newest block so steady-state polls stay inside the
// cache's live window instead of overshooting into external upstreams.
func (n *Network) virtualFilterHead(ctx context.Context, req *common.NormalizedRequest) (int64, string, int64, error) {
	// Keep the network's block clock and CacheHead poller active while filters poll.
	n.readLatest(ctx)

	h := n.EvmHead(ctx, req)
	target := h.Latest
	var targetHash string
	if target > 0 && h.LatestHash != ([32]byte{}) {
		targetHash = "0x" + hex.EncodeToString(h.LatestHash[:])
	}
	finalized := h.Finalized

	if n.virtualFiltersFollowCacheHead() && n.cacheHead != nil {
		if cacheNum, fresh := n.cacheHead.FreshHead(); fresh && cacheNum > 0 {
			if target <= 0 || cacheNum < target {
				target = cacheNum
				targetHash = n.pinnedBlockHash(target)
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
		targetHash = n.pinnedBlockHash(target)
	}

	if target <= 0 {
		return 0, "", finalized, errors.New("network head block is not yet available")
	}
	if finalized > target {
		finalized = target
	}
	return target, targetHash, finalized, nil
}

func (n *Network) pinnedBlockHash(blockNum int64) string {
	if blockNum < 0 || n.chainTracker == nil {
		return ""
	}
	c, pinned := n.chainTracker.View().PinAt(uint64(blockNum))
	if !pinned || c.Hash == ([32]byte{}) {
		return ""
	}
	return "0x" + hex.EncodeToString(c.Hash[:])
}

// resolveFilterStartBlock returns the next block number to deliver and whether
// a tip reorganization rewound the cursor. When CursorBlock is at or below
// finalizedBlock, the check is skipped because finalized blocks are immutable.
func (n *Network) resolveFilterStartBlock(
	ctx context.Context,
	req *common.NormalizedRequest,
	state *virtualFilterState,
	finalizedBlock int64,
) (int64, bool, error) {
	nextBlock := state.CursorBlock + 1
	if state.CursorBlock < 0 || state.CursorHash == "" || state.CursorBlock <= finalizedBlock {
		return nextBlock, false, nil
	}

	curHash, err := n.canonicalBlockHash(ctx, req, state.CursorBlock)
	if err != nil {
		return 0, false, err
	}
	if curHash == "" || strings.EqualFold(curHash, state.CursorHash) {
		return nextBlock, false, nil
	}

	// Cursor block reorganized: find the highest surviving ancestor in History.
	minFloor := state.CursorBlock - int64(n.virtualFiltersReorgWindow())
	if minFloor < 0 {
		minFloor = 0
	}
	if finalizedBlock > minFloor {
		minFloor = finalizedBlock
	}

	for i := len(state.History) - 1; i >= 0; i-- {
		cp := state.History[i]
		if cp.Number >= state.CursorBlock || cp.Number < minFloor || cp.Hash == "" {
			continue
		}
		h, herr := n.canonicalBlockHash(ctx, req, cp.Number)
		if herr != nil {
			return 0, false, herr
		}
		if h != "" && strings.EqualFold(h, cp.Hash) {
			return cp.Number + 1, true, nil
		}
	}

	// No earlier checkpoint matched: replay from the bounded reorg floor.
	return minFloor, true, nil
}

func (n *Network) canonicalBlockHash(ctx context.Context, req *common.NormalizedRequest, blockNum int64) (string, error) {
	if h := n.pinnedBlockHash(blockNum); h != "" {
		return h, nil
	}
	h, subResp, err := n.fetchBlockHashByNumber(ctx, req, blockNum)
	if subResp != nil {
		subResp.Release()
	}
	return h, err
}

func (n *Network) resolveBlockHashForCursor(
	ctx context.Context,
	req *common.NormalizedRequest,
	endBlock, targetHead int64,
	targetHash string,
	rawLogs []byte,
) string {
	if endBlock == targetHead && targetHash != "" {
		return targetHash
	}
	if h := n.pinnedBlockHash(endBlock); h != "" {
		return h
	}
	if h := extractLastLogBlockHash(rawLogs, endBlock); h != "" {
		return h
	}
	h, subResp, err := n.fetchBlockHashByNumber(ctx, req, endBlock)
	if subResp != nil {
		subResp.Release()
	}
	if err != nil {
		// Best-effort: losing cursorHash degrades only reorg replay on the next poll,
		// not delivery of this already-fetched response.
		return ""
	}
	return h
}

func (n *Network) fetchBlockHashByNumber(ctx context.Context, parentReq *common.NormalizedRequest, blockNum int64) (string, *common.NormalizedResponse, error) {
	subResp, err := n.forwardVirtualFilterSubRequest(ctx, parentReq, "eth_getBlockByNumber", []interface{}{formatHexUint64(uint64(blockNum)), false})
	if err != nil {
		return "", nil, err
	}
	jrr, err := subResp.JsonRpcResponse(ctx)
	if err != nil || jrr == nil {
		subResp.Release()
		if err != nil {
			return "", nil, err
		}
		return "", nil, errors.New("empty eth_getBlockByNumber response")
	}
	raw := bytes.TrimSpace(jrr.GetResultBytes())
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", subResp, nil
	}
	var hdr struct {
		Hash string `json:"hash"`
	}
	if err := common.SonicCfg.Unmarshal(raw, &hdr); err != nil {
		subResp.Release()
		return "", nil, err
	}
	return strings.ToLower(strings.TrimSpace(hdr.Hash)), subResp, nil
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
	var hexNum string
	if err := common.SonicCfg.Unmarshal(jrr.GetResultBytes(), &hexNum); err != nil {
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
	srq.SetID(util.RandomID())
	subReq := common.NewNormalizedRequestFromJsonRpcRequest(srq)
	if parentReq != nil {
		if dr := parentReq.Directives(); dr != nil {
			subReq.SetDirectives(dr.Clone())
		}
		subReq.SetParentRequestId(parentReq.ID())
		if agentName := parentReq.AgentName(); agentName != "" && agentName != "unknown" {
			subReq.SetAgentName(agentName)
		}
	}
	subReq.SetNetwork(n)

	if n.architectureHandler != nil {
		if handled, resp, err := n.architectureHandler.HandleProjectPreForward(ctx, n, subReq); handled {
			return n.architectureHandler.HandleNetworkPostForward(ctx, n, subReq, resp, err)
		}
	}
	resp, err := n.Forward(ctx, subReq)
	if n.architectureHandler != nil {
		return n.architectureHandler.HandleNetworkPostForward(ctx, n, subReq, resp, err)
	}
	return resp, err
}

func (n *Network) loadVirtualFilterState(ctx context.Context, filterID, userId string) (*virtualFilterState, bool, error) {
	store := n.virtualFilterStore()
	if store == nil {
		return nil, false, errors.New("virtual filter store is unavailable")
	}
	raw, err := store.GetValue(ctx, n.virtualFilterKey(filterID))
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var st virtualFilterState
	if err := common.SonicCfg.Unmarshal(raw, &st); err != nil {
		return nil, false, nil
	}
	if st.UserId != userId {
		return nil, false, nil
	}
	return &st, true, nil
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

func (n *Network) deleteVirtualFilterState(ctx context.Context, filterID string) error {
	store := n.virtualFilterStore()
	if store == nil {
		return errors.New("virtual filter store is unavailable")
	}
	return store.DeleteValue(ctx, n.virtualFilterKey(filterID))
}

// maybeTouchVirtualFilter lazily renews the filter's sliding TTL once at least
// a quarter of the TTL has elapsed, avoiding a Redis write on every empty poll.
func (n *Network) maybeTouchVirtualFilter(ctx context.Context, filterID string, st *virtualFilterState) {
	ttl := n.virtualFiltersTtl()
	if ttl <= 0 {
		return
	}
	nowMs := time.Now().UnixMilli()
	if nowMs-st.TouchedAtMs < (ttl / 4).Milliseconds() {
		return
	}
	st.TouchedAtMs = nowMs
	if err := n.saveVirtualFilterState(ctx, filterID, st); err != nil {
		n.logger.Debug().Err(err).Str("filterId", filterID).Msg("failed to renew virtual filter TTL")
	}
}

func (n *Network) checkVirtualFilterLimits(obj map[string]interface{}) error {
	if n.cfg == nil || n.cfg.Evm == nil {
		return nil
	}
	if maxAddr := n.cfg.Evm.GetLogsMaxAllowedAddresses; maxAddr > 0 {
		if arr, ok := obj["address"].([]interface{}); ok && int64(len(arr)) > maxAddr {
			return common.NewErrGetLogsExceededMaxAllowedAddresses(int64(len(arr)), maxAddr)
		}
	}
	if maxTopics := n.cfg.Evm.GetLogsMaxAllowedTopics; maxTopics > 0 {
		if arr, ok := obj["topics"].([]interface{}); ok && int64(len(arr)) > maxTopics {
			return common.NewErrGetLogsExceededMaxAllowedTopics(int64(len(arr)), maxTopics)
		}
	}
	return nil
}

type blockParamKind uint8

const (
	blockParamDefault blockParamKind = iota
	blockParamConcrete
	blockParamEarliest
	blockParamLatest
	blockParamSafe
	blockParamFinalized
	blockParamPending
)

func parseFilterBlockParam(v interface{}) (string, blockParamKind, int64, error) {
	if v == nil {
		return "", blockParamDefault, 0, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", blockParamDefault, 0, fmt.Errorf("expected hex string or block tag")
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", blockParamDefault, 0, nil
	}
	switch strings.ToLower(trimmed) {
	case "earliest":
		return "earliest", blockParamEarliest, 0, nil
	case "latest":
		return "latest", blockParamLatest, 0, nil
	case "safe":
		return "safe", blockParamSafe, 0, nil
	case "finalized":
		return "finalized", blockParamFinalized, 0, nil
	case "pending":
		return "pending", blockParamPending, 0, nil
	}
	if !strings.HasPrefix(trimmed, "0x") && !strings.HasPrefix(trimmed, "0X") {
		return "", blockParamDefault, 0, fmt.Errorf("invalid block parameter %q", s)
	}
	n, err := common.HexToInt64(trimmed)
	if err != nil || n < 0 {
		return "", blockParamDefault, 0, fmt.Errorf("invalid hex block number %q", s)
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

func extractJSONArrayResult(ctx context.Context, resp *common.NormalizedResponse) ([]byte, error) {
	jrr, err := resp.JsonRpcResponse(ctx)
	if err != nil {
		return nil, err
	}
	if jrr == nil {
		return []byte("[]"), nil
	}
	raw := bytes.TrimSpace(jrr.GetResultBytes())
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return []byte("[]"), nil
	}
	if raw[0] != '[' {
		return nil, fmt.Errorf("unexpected non-array result from eth_getLogs")
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return cp, nil
}

func extractLastLogBlockHash(rawLogs []byte, targetBlock int64) string {
	trimmed := bytes.TrimSpace(rawLogs)
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return ""
	}
	var entries []struct {
		BlockNumber string `json:"blockNumber"`
		BlockHash   string `json:"blockHash"`
	}
	if err := common.SonicCfg.Unmarshal(trimmed, &entries); err != nil || len(entries) == 0 {
		return ""
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].BlockHash == "" || entries[i].BlockNumber == "" {
			continue
		}
		if bn, err := common.HexToInt64(entries[i].BlockNumber); err == nil && bn == targetBlock {
			return strings.ToLower(strings.TrimSpace(entries[i].BlockHash))
		}
	}
	return ""
}

func appendFilterCheckpoint(history []virtualFilterCheckpoint, blockNum int64, hash string) []virtualFilterCheckpoint {
	if hash == "" {
		return history
	}
	cut := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Number == blockNum {
			history[i].Hash = hash
			return history[:i+1]
		}
		if history[i].Number < blockNum {
			cut = i + 1
			break
		}
	}
	history = append(history[:cut], virtualFilterCheckpoint{Number: blockNum, Hash: hash})
	if len(history) > maxVirtualFilterHistory {
		history = append([]virtualFilterCheckpoint(nil), history[len(history)-maxVirtualFilterHistory:]...)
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
