package evm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// resolveBlockTagForGetLogs attempts to resolve a block tag (like "latest", "finalized")
// to a hex block number string and its int64 value. If the value is already a hex number,
// it parses and returns it. If the tag cannot be resolved (e.g., "safe", "pending", or
// network state not available), it returns empty string and 0.
// This allows eth_getLogs hooks to validate block ranges even when tags are used.
func resolveBlockTagForGetLogs(ctx context.Context, network common.Network, blockValue string) (hexStr string, blockNum int64) {
	if blockValue == "" {
		return "", 0
	}

	// If already a hex number, parse and return it
	if strings.HasPrefix(blockValue, "0x") {
		bn, err := strconv.ParseInt(blockValue, 0, 64)
		if err != nil {
			return "", 0
		}
		return blockValue, bn
	}

	// Resolve latest/finalized to the Head of the request bound to ctx.
	var bn int64
	switch blockValue {
	case "latest":
		bn = common.EvmHeadOf(network, ctx, nil).Latest
	case "finalized":
		bn = common.EvmHeadOf(network, ctx, nil).Finalized
	}
	if hx, err := common.NormalizeHex(bn); bn > 0 && err == nil {
		return hx, bn
	}

	// Tag could not be resolved (e.g., "safe", "pending", "earliest", or no state available)
	return "", 0
}

// getLogsConcreteRangeSize returns the block-range size (toBlock-fromBlock+1) for an
// eth_getLogs request whose bounds are already concrete hex numbers, with ok=true. It
// returns ok=false when the request carries no numeric range — block tags (e.g. "latest"),
// an EIP-234 blockHash filter, or malformed params — since those cannot be attributed to a
// fixed range without network state. Unlike resolveBlockTagForGetLogs it performs no tag
// resolution and no network I/O, so it is safe to call on hot paths such as cache hits,
// where a cached getLogs always carries concrete bounds.
func getLogsConcreteRangeSize(ctx context.Context, rpcReq *common.JsonRpcRequest) (float64, bool) {
	if rpcReq == nil {
		return 0, false
	}
	rpcReq.RLockWithTrace(ctx)
	defer rpcReq.RUnlock()
	if len(rpcReq.Params) < 1 {
		return 0, false
	}
	filter, ok := rpcReq.Params[0].(map[string]interface{})
	if !ok {
		return 0, false
	}
	if _, ok := filter["blockHash"].(string); ok {
		return 0, false
	}
	fbStr, _ := filter["fromBlock"].(string)
	tbStr, _ := filter["toBlock"].(string)
	if !strings.HasPrefix(fbStr, "0x") || !strings.HasPrefix(tbStr, "0x") {
		return 0, false
	}
	fromBlock, err := common.HexToInt64(fbStr)
	if err != nil {
		return 0, false
	}
	toBlock, err := common.HexToInt64(tbStr)
	if err != nil {
		return 0, false
	}
	// fromBlock >= 0 admits genesis-anchored ranges (0x0-...). Safe here because this
	// helper only accepts concrete 0x hex — unlike the block-tag resolver, a 0 lower
	// bound can only mean genesis, never an unresolved tag.
	if fromBlock >= 0 && toBlock >= fromBlock {
		return float64(toBlock - fromBlock + 1), true
	}
	return 0, false
}

// GetLogsBlockHash returns the EIP-234 filter blockHash string carried by an
// eth_getLogs request, or "" when the request is a numbered/tag range or not a
// valid eth_getLogs filter object. Performs no network I/O and never mutates rq.
func GetLogsBlockHash(ctx context.Context, rq *common.NormalizedRequest) string {
	if rq == nil {
		return ""
	}
	jrq, err := rq.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return ""
	}
	jrq.RLockWithTrace(ctx)
	defer jrq.RUnlock()
	if len(jrq.Params) < 1 {
		return ""
	}
	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		return ""
	}
	bh, _ := filter["blockHash"].(string)
	return bh
}

func buildGetLogsByBlockHashRequest(blockHash string, address interface{}, topics interface{}) (*common.JsonRpcRequest, error) {
	filter := map[string]interface{}{
		"blockHash": blockHash,
	}
	if address != nil {
		filter["address"] = address
	}
	if topics != nil {
		filter["topics"] = topics
	}
	jrq := common.NewJsonRpcRequest("eth_getLogs", []interface{}{filter})
	if err := jrq.SetID(util.RandomID()); err != nil {
		return nil, err
	}
	return jrq, nil
}

func BuildGetLogsRequest(fromBlock, toBlock int64, address interface{}, topics interface{}) (*common.JsonRpcRequest, error) {
	fb, err := common.NormalizeHex(fromBlock)
	if err != nil {
		return nil, err
	}
	tb, err := common.NormalizeHex(toBlock)
	if err != nil {
		return nil, err
	}
	filter := map[string]interface{}{
		"fromBlock": fb,
		"toBlock":   tb,
	}
	if address != nil {
		filter["address"] = address
	}
	if topics != nil {
		filter["topics"] = topics
	}
	jrq := common.NewJsonRpcRequest("eth_getLogs", []interface{}{filter})
	err = jrq.SetID(util.RandomID())
	if err != nil {
		return nil, err
	}

	return jrq, nil
}

// getLogsFilterCounts returns the address count and the topic0 count of an
// eth_getLogs filter, the two dimensions the network hard limits cap. Only
// topic0 is counted: an array at topics[0] counts its length, a non-nil value
// counts as 1. The caller must hold the request's read lock.
func getLogsFilterCounts(filter map[string]interface{}) (addrCount, topicCount int64) {
	if addrs, ok := filter["address"].([]interface{}); ok {
		addrCount = int64(len(addrs))
	}
	if tps, ok := filter["topics"].([]interface{}); ok && len(tps) > 0 {
		if t0arr, ok := tps[0].([]interface{}); ok {
			topicCount = int64(len(t0arr))
		} else if tps[0] != nil {
			topicCount = 1
		}
	}
	return addrCount, topicCount
}

// checkGetLogsFilterValues refuses an address that is not 20 bytes, a topic
// that is not 32 bytes, and more than 4 topic positions. Nodes refuse these
// too, but a cache connector may drop a value it cannot parse instead, which
// widens the filter: prism once answered a 32-byte "address" with every log in
// the range, 11.5 MB per 100 blocks. The caller must hold the read lock.
func checkGetLogsFilterValues(filter map[string]interface{}) error {
	if err := checkGetLogsFilterField(filter["address"], "address", 20); err != nil {
		return err
	}
	switch topics := filter["topics"].(type) {
	case nil:
	case []interface{}:
		if len(topics) > 4 {
			return common.NewErrInvalidRequest(fmt.Errorf("topics: at most 4 positions, got %d", len(topics)))
		}
		for position, topic := range topics {
			if err := checkGetLogsFilterField(topic, fmt.Sprintf("topics[%d]", position), 32); err != nil {
				return err
			}
		}
	default:
		return common.NewErrInvalidRequest(fmt.Errorf("topics: expected an array, got %T", topics))
	}
	return nil
}

// checkGetLogsFilterField accepts null (no constraint), one 0x-hex value of
// exactly size bytes, or an array of them.
func checkGetLogsFilterField(value interface{}, field string, size int) error {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		return checkGetLogsFilterValue(v, field, size)
	case []interface{}:
		for index, item := range v {
			s, ok := item.(string)
			if !ok {
				return common.NewErrInvalidRequest(fmt.Errorf("%s[%d]: expected a hex string, got %T", field, index, item))
			}
			if err := checkGetLogsFilterValue(s, fmt.Sprintf("%s[%d]", field, index), size); err != nil {
				return err
			}
		}
		return nil
	default:
		return common.NewErrInvalidRequest(fmt.Errorf("%s: expected a hex string or an array, got %T", field, value))
	}
}

func checkGetLogsFilterValue(value, field string, size int) error {
	digits, ok := strings.CutPrefix(value, "0x")
	if !ok {
		digits, ok = strings.CutPrefix(value, "0X")
	}
	if ok && len(digits) == 2*size && isHexDigits(digits) {
		return nil
	}
	return common.NewErrInvalidRequest(fmt.Errorf("%s: expected %d bytes of 0x-hex, got %q", field, size, value))
}

func isHexDigits(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

// resolveGetLogsMaxAllowedRange returns the effective eth_getLogs block-range
// limit for this request on network n. When the request carries a user with a
// RateLimitBudget that configures getLogsMaxAllowedRange or a matching
// getLogsMaxAllowedRangeByNetwork entry, that budget limit overrides the
// network default; otherwise evm.getLogsMaxAllowedRange applies.
func resolveGetLogsMaxAllowedRange(n common.Network, nq *common.NormalizedRequest) int64 {
	if n == nil {
		return 0
	}
	if nq != nil {
		if user := nq.User(); user != nil && user.RateLimitBudget != "" {
			if resolver, ok := n.(common.RateLimitBudgetResolver); ok {
				if bcfg := resolver.GetRateLimitBudgetConfig(user.RateLimitBudget); bcfg != nil {
					if maxRange := bcfg.ResolveGetLogsMaxAllowedRange(n.Id(), n.Label()); maxRange > 0 {
						return maxRange
					}
				}
			}
		}
	}
	if ncfg := n.Config(); ncfg != nil && ncfg.Evm != nil {
		return ncfg.Evm.GetLogsMaxAllowedRange
	}
	return 0
}

// checkGetLogsHardLimits resolves an eth_getLogs range and enforces the
// hard limits (getLogsMaxAllowedRange/Addresses/Topics, including any
// per-budget range override). They depend only on network/budget config and
// caller identity, never on the selected upstreams, so the project hook can
// enforce them before the cache read: a request that will be refused must not
// cost a cache connector first.
//
// resolved is false when either bound cannot be resolved to a block number
// (unresolvable tag, no state yet); no limit is checked then and the request
// passes through, as it always has.
func checkGetLogsHardLimits(ctx context.Context, n common.Network, nq *common.NormalizedRequest, fbStr, tbStr string, addrCount, topicCount int64) (fromBlock, toBlock int64, resolved bool, err error) {
	fromHex, fromBlock := resolveBlockTagForGetLogs(ctx, n, fbStr)
	toHex, toBlock := resolveBlockTagForGetLogs(ctx, n, tbStr)
	// Block 0 is genesis: the resolver returns ("0x0", 0). An unresolved tag
	// returns ("", 0). A numeric check treats genesis as unresolved and skips
	// every hard limit, so an over-cap 0x0–0xN request is still served from cache.
	if fromHex == "" || toHex == "" {
		return fromBlock, toBlock, false, nil
	}
	if fromBlock > toBlock {
		return fromBlock, toBlock, true, common.NewErrInvalidRequest(
			errors.New("fromBlock (" + strconv.FormatInt(fromBlock, 10) + ") must be less than or equal to toBlock (" + strconv.FormatInt(toBlock, 10) + ")"),
		)
	}
	requestRange := toBlock - fromBlock + 1
	if maxRange := resolveGetLogsMaxAllowedRange(n, nq); maxRange > 0 && requestRange > maxRange {
		return fromBlock, toBlock, true, common.NewErrGetLogsExceededMaxAllowedRange(requestRange, maxRange)
	}
	ncfg := n.Config()
	if ncfg == nil || ncfg.Evm == nil {
		return fromBlock, toBlock, true, nil
	}
	if maxAddrs := ncfg.Evm.GetLogsMaxAllowedAddresses; maxAddrs > 0 && addrCount > maxAddrs {
		return fromBlock, toBlock, true, common.NewErrGetLogsExceededMaxAllowedAddresses(addrCount, maxAddrs)
	}
	if maxTopics := ncfg.Evm.GetLogsMaxAllowedTopics; maxTopics > 0 && topicCount > maxTopics {
		return fromBlock, toBlock, true, common.NewErrGetLogsExceededMaxAllowedTopics(topicCount, maxTopics)
	}
	return fromBlock, toBlock, true, nil
}

// projectPreForward_eth_getLogs runs at the project level, before the
// multiplexer, the cache read and upstream selection. It records the requested
// block-range size distribution and refuses requests that break the network's
// hard limits (see checkGetLogsHardLimits), so an over-cap request never
// reaches a cache connector. It never modifies the request.
func projectPreForward_eth_getLogs(ctx context.Context, n common.Network, nq *common.NormalizedRequest) (handled bool, resp *common.NormalizedResponse, err error) {
	if nq == nil || n == nil {
		return false, nil, nil
	}
	jrq, err := nq.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return false, nil, nil
	}
	jrq.RLockWithTrace(ctx)
	if len(jrq.Params) < 1 {
		jrq.RUnlock()
		return false, nil, nil
	}
	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		jrq.RUnlock()
		return false, nil, nil
	}
	// Before the blockHash short-circuit: a widened filter costs a whole block
	// there too. Derived sub-requests carry their parent's checked filter.
	if nq.ParentRequestId() == nil && !nq.IsCompositeRequest() {
		if err := checkGetLogsFilterValues(filter); err != nil {
			jrq.RUnlock()
			return true, nil, err
		}
	}
	// EIP-234 short-circuit (blockHash): no range size applicable
	if _, ok := filter["blockHash"].(string); ok {
		jrq.RUnlock()
		return false, nil, nil
	}
	// Bounds may be hex, tags, or absent ("latest", spec §7 family 4)
	fbStr := rangeBound(filter, "fromBlock")
	tbStr := rangeBound(filter, "toBlock")
	addrCount, topicCount := getLogsFilterCounts(filter)
	jrq.RUnlock()

	// Network.Forward binds the request before its own pre-forward, but this
	// hook runs first, before the cache read. latest/finalized resolution
	// scopes the tip to the request's use-upstream selector via this context
	// value. Without it the unscoped tip is used: a range that fits the
	// selected upstream is rejected, and a range that exceeds it can still
	// be served from cache.
	limitCtx := context.WithValue(ctx, common.RequestContextKey, nq)
	fromBlock, toBlock, resolved, limitErr := checkGetLogsHardLimits(limitCtx, n, nq, fbStr, tbStr, addrCount, topicCount)

	if resolved && toBlock >= fromBlock {
		rangeSize := float64(toBlock - fromBlock + 1)
		finalityStr := nq.Finality(ctx).String()
		telemetry.MetricNetworkEvmGetLogsRangeRequested.
			WithLabelValues(
				n.ProjectId(),
				n.Label(),
				"eth_getLogs",
				nq.UserId(),
				finalityStr,
			).
			Observe(rangeSize)
	}
	// Derived sub-requests (splits, eth_query shims) are checked by their parent;
	// keep them exempt here exactly as networkPreForward_eth_getLogs does.
	if resolved && nq.ParentRequestId() == nil && !nq.IsCompositeRequest() {
		if limitErr != nil {
			return true, nil, limitErr
		}
		if err := admitClientBatchGetLogsRange(n, nq, toBlock-fromBlock+1); err != nil {
			return true, nil, err
		}
	}
	return false, nil, nil
}

// admitClientBatchGetLogsRange holds the eth_getLogs requests of one client
// batch to getLogsMaxAllowedBatchRange blocks in total on n, so one HTTP
// request cannot carry more range work than the network allows a batch.
func admitClientBatchGetLogsRange(n common.Network, nq *common.NormalizedRequest, blocks int64) error {
	batch := nq.ClientBatch()
	if batch == nil {
		return nil
	}
	ncfg := n.Config()
	if ncfg == nil || ncfg.Evm == nil || ncfg.Evm.GetLogsMaxAllowedBatchRange <= 0 {
		return nil
	}
	maxBlocks := ncfg.Evm.GetLogsMaxAllowedBatchRange
	if total, ok := batch.AdmitGetLogsRange(n.Id(), blocks, maxBlocks); !ok {
		return common.NewErrGetLogsExceededMaxAllowedBatchRange(total, maxBlocks)
	}
	return nil
}

// networkPreForward_eth_getLogs performs network-level validation, and splits
// a range in two cases. It runs after the cache missed the whole range.
//
//   - The range runs past the newest block the cache holds (cacheLogsHead):
//     a range store such as Prism refuses such a range whole. The range
//     splits there: the cache serves everything up to its head in one read,
//     and only the blocks above it go to upstreams. Else every upstream piece
//     below would read the cache again, cut to that upstream's threshold.
//   - Consensus will vote on it. Otherwise range splitting is per upstream,
//     in upstreamPreForward_eth_getLogs: one upstream's small limit must not
//     cut the range for every other upstream. Under consensus every
//     participant would split the whole range again, so the range splits
//     once here, at the smallest threshold of ups, and each piece is voted
//     on alone.
//
// The hard limits are re-checked here as a backstop for callers that reach
// Network.Forward without the project hook; normally projectPreForward_eth_getLogs
// has already refused an over-cap request before the cache read.
func networkPreForward_eth_getLogs(ctx context.Context, n common.Network, ups []common.Upstream, nrq *common.NormalizedRequest) (handled bool, resp *common.NormalizedResponse, err error) {
	if nrq == nil || n == nil {
		return false, nil, nil
	}

	// Avoid re-entrancy for derived sub-requests
	if nrq.ParentRequestId() != nil || nrq.IsCompositeRequest() {
		return false, nil, nil
	}

	jrq, err := nrq.JsonRpcRequest(ctx)
	if err != nil {
		return true, nil, err
	}

	jrq.RLock()
	if len(jrq.Params) < 1 {
		jrq.RUnlock()
		return false, nil, nil
	}
	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		jrq.RUnlock()
		return false, nil, nil
	}
	if err := checkGetLogsFilterValues(filter); err != nil {
		jrq.RUnlock()
		return true, nil, err
	}

	// EIP-234 short-circuit
	if bh, ok := filter["blockHash"].(string); ok && bh != "" {
		jrq.RUnlock()
		return false, nil, nil
	}

	fbStr := rangeBound(filter, "fromBlock")
	tbStr := rangeBound(filter, "toBlock")
	sentAsTag := rangeSentAsTag(filter)
	address, topics := filter["address"], filter["topics"]
	addrCount, topicCount := getLogsFilterCounts(filter)
	jrq.RUnlock()

	// Resolve block tags (like "latest", "finalized") and enforce the hard limits.
	// If either bound cannot be resolved (e.g., "safe", "pending", or no state
	// available), pass through to upstream without validation.
	fromBlock, toBlock, resolved, err := checkGetLogsHardLimits(ctx, n, nrq, fbStr, tbStr, addrCount, topicCount)
	if !resolved {
		return false, nil, nil
	}
	if err != nil {
		return true, nil, err
	}

	// A range sent as a tag moves with the head: it goes whole.
	if sentAsTag {
		return false, nil, nil
	}
	var subRequests []ethGetLogsSubRequest
	useNetBulkhead := true
	if head, ok := cacheLogsHead(ctx, nrq); ok && fromBlock <= head && head < toBlock {
		subRequests = []ethGetLogsSubRequest{
			{fromBlock: fromBlock, toBlock: head, address: address, topics: topics},
			{fromBlock: head + 1, toBlock: toBlock, address: address, topics: topics},
		}
		// Piece 1 reads the cache and piece 2 may fan out inside
		// upstreamPreForward_eth_getLogs; let the inner fan-out acquire the
		// per-network split bulkhead instead of consuming or bypassing it here.
		useNetBulkhead = false
	} else if threshold := minGetLogsSplitThreshold(ups); threshold > 0 && toBlock-fromBlock+1 > threshold && common.RunsConsensus(n, ctx, nrq) {
		subRequests = getLogsRangePieces(fromBlock, toBlock, threshold, address, topics)
	} else {
		return false, nil, nil
	}
	skipCache := ""
	if dirs := nrq.Directives(); dirs != nil {
		skipCache = dirs.SkipCacheRead
	}
	merged, fromCache, err := executeGetLogsSubRequestsWithBulkhead(ctx, n, nrq, subRequests, skipCache, "", useNetBulkhead)
	if err != nil {
		return true, nil, err
	}
	return true, common.NewNormalizedResponse().WithRequest(nrq).WithJsonRpcResponse(merged).SetFromCache(fromCache).SetSource(common.SourceSplit), nil
}

// cacheLogsHead is the newest block the cache req reads holds for its
// eth_getLogs (EvmJsonRpcCache.LogsHead); false without such a cache.
func cacheLogsHead(ctx context.Context, req *common.NormalizedRequest) (int64, bool) {
	cache, ok := req.CacheDal().(*EvmJsonRpcCache)
	if !ok || cache == nil {
		return 0, false
	}
	return cache.LogsHead(ctx, req)
}

// minGetLogsSplitThreshold is the smallest positive
// getLogsAutoSplittingRangeThreshold of ups, or 0 when none has one.
func minGetLogsSplitThreshold(ups []common.Upstream) int64 {
	threshold := int64(0)
	for _, u := range ups {
		if u == nil || u.Config() == nil || u.Config().Evm == nil {
			continue
		}
		if th := u.Config().Evm.GetLogsAutoSplittingRangeThreshold; th > 0 && (threshold == 0 || th < threshold) {
			threshold = th
		}
	}
	return threshold
}

// getLogsRangePieces cuts fromBlock..toBlock into contiguous pieces of at
// most size blocks.
func getLogsRangePieces(fromBlock, toBlock, size int64, address, topics interface{}) []ethGetLogsSubRequest {
	pieces := make([]ethGetLogsSubRequest, 0, (toBlock-fromBlock)/size+1)
	for sb := fromBlock; sb <= toBlock; {
		eb := min(sb+size-1, toBlock)
		pieces = append(pieces, ethGetLogsSubRequest{
			fromBlock: sb,
			toBlock:   eb,
			address:   address,
			topics:    topics,
		})
		sb = eb + 1
	}
	return pieces
}

// upstreamPreForward_eth_getLogs checks the range against u's block
// availability (when the network enforces it) and splits a range larger than
// u's getLogsAutoSplittingRangeThreshold into pieces pinned to u. A failed
// piece fails this attempt, so the network's retry gives the whole range to
// the next upstream, which splits it to its own threshold or not at all.
func upstreamPreForward_eth_getLogs(ctx context.Context, n common.Network, u common.Upstream, nrq *common.NormalizedRequest) (handled bool, resp *common.NormalizedResponse, err error) {
	up, ok := u.(common.EvmUpstream)
	if !ok {
		n.Logger().Warn().Interface("upstream", u).Object("request", nrq).Msg("passed upstream is not a common.EvmUpstream")
		return false, nil, nil
	}

	ncfg := n.Config()
	enforceRange := ncfg != nil &&
		ncfg.Evm != nil &&
		ncfg.Evm.Integrity != nil &&
		ncfg.Evm.Integrity.EnforceGetLogsBlockRange != nil &&
		*ncfg.Evm.Integrity.EnforceGetLogsBlockRange
	staticThreshold := int64(0)
	if ucfg := u.Config(); ucfg != nil && ucfg.Evm != nil {
		staticThreshold = ucfg.Evm.GetLogsAutoSplittingRangeThreshold
	}
	if !enforceRange && staticThreshold <= 0 {
		return false, nil, nil
	}
	ctx, span := common.StartDetailSpan(ctx, "Upstream.PreForwardHook.eth_getLogs", trace.WithAttributes(
		attribute.String("request.id", fmt.Sprintf("%v", nrq.ID())),
		attribute.String("network.id", n.Id()),
		attribute.String("upstream.id", up.Id()),
	))
	defer span.End()

	jrq, err := nrq.JsonRpcRequest(ctx)
	if err != nil {
		return true, nil, err
	}

	jrq.RLock()
	if len(jrq.Params) < 1 {
		jrq.RUnlock()
		return false, nil, nil
	}
	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		jrq.RUnlock()
		return false, nil, nil
	}

	// EIP 234: a blockHash filter names one block: never split, never rewrite
	// blockHash, never mutate req.EvmBlockNumber, and never wait on
	// EvmAwaitRangeHolder. Enforce configured block availability bounds when
	// the block number is already known in memory (0 RPC calls).
	blockHash, ok := filter["blockHash"].(string)
	if ok && blockHash != "" {
		jrq.RUnlock()
		if enforceRange {
			if err := checkBlockHashAvailability(ctx, n, nrq, up, blockHash); err != nil {
				return true, nil, err
			}
		}
		return false, nil, nil
	}

	fb := rangeBound(filter, "fromBlock")
	tb := rangeBound(filter, "toBlock")
	sentAsTag := rangeSentAsTag(filter)
	address, topics := filter["address"], filter["topics"]
	jrq.RUnlock()

	// Resolve block tags (like "latest", "finalized") to hex numbers.
	// If tags cannot be resolved (e.g., "safe", "pending", or no state available),
	// pass through to upstream without validation or splitting.
	fromHex, fromBlock := resolveBlockTagForGetLogs(ctx, n, fb)
	toHex, toBlock := resolveBlockTagForGetLogs(ctx, n, tb)

	// If either block couldn't be resolved to a number, skip validation and pass to upstream.
	// "0x0" is genesis, not unresolved — only an empty hex means the tag did not resolve.
	if fromHex == "" || toHex == "" {
		return false, nil, nil
	}

	if enforceRange {
		if fromBlock > toBlock {
			return true, nil, common.NewErrInvalidRequest(
				errors.New("fromBlock (" + strconv.FormatInt(fromBlock, 10) + ") must be less than or equal to toBlock (" + strconv.FormatInt(toBlock, 10) + ")"),
			)
		}
		if err := CheckBlockRangeAvailability(ctx, n, nrq, up, "eth_getLogs", fromBlock, toBlock); err != nil {
			return true, nil, err
		}
	}

	// Keep learned caps strictly off networks that configure any eth_getLogs
	// consensus policy: a learned split pins each child via UseUpstream, which
	// can shift finality classification (especially when providers report
	// different finalized heights) and push a child into or out of a quorum.
	threshold := staticThreshold
	if !common.RunsConsensus(n, ctx, nrq) && !networkHasGetLogsConsensusPolicy(n) {
		threshold = effectiveGetLogsSplitThreshold(n, u)
	}

	// A range sent as a tag moves with the head: it goes whole.
	if sentAsTag || threshold <= 0 || toBlock-fromBlock+1 <= threshold {
		return false, nil, nil
	}
	subRequests := getLogsRangePieces(fromBlock, toBlock, threshold, address, topics)
	span.SetAttributes(attribute.Int("split.pieces", len(subRequests)))
	// The parent range already checked cache before upstream selection (and
	// networkPreForward_eth_getLogs already served any prefix below the cache
	// head). Skip redundant cache reads against read-only / head-reporting
	// range-store connectors on upstream-pinned split pieces while keeping
	// exact-key writable caches (memory/redis) eligible for cached sub-ranges.
	skipCache := ""
	if dirs := nrq.Directives(); dirs != nil {
		skipCache = dirs.SkipCacheRead
	}
	if cache, ok := nrq.CacheDal().(*EvmJsonRpcCache); ok && cache != nil {
		skipCache = cache.LogsSplitSkipCacheRead(ctx, nrq)
	}
	merged, fromCache, err := executeGetLogsSubRequests(ctx, n, nrq, subRequests, skipCache, up.Id())
	if err != nil {
		return true, nil, err
	}
	return true, common.NewNormalizedResponse().WithRequest(nrq).WithJsonRpcResponse(merged).SetFromCache(fromCache).SetUpstream(up), nil
}

// networkPostForward_eth_getLogs normalizes a final absent (`null`) result to
// `[]` for client compatibility and performs reactive error-based splitting on
// range-too-large errors. Normalization runs here (after failover and consensus)
// rather than per-upstream so a lagging node's `null` stays ResultAbsent during
// failover and never masquerades as a confirmed `[]` vote.
func networkPostForward_eth_getLogs(ctx context.Context, n common.Network, rq *common.NormalizedRequest, rs *common.NormalizedResponse, re error) (*common.NormalizedResponse, error) {
	if re == nil {
		return NormalizeRangeAbsentResponse(ctx, rq, rs)
	}
	ncfg := n.Config()
	if ncfg == nil || ncfg.Evm == nil || ncfg.Evm.GetLogsSplitOnError == nil || !*ncfg.Evm.GetLogsSplitOnError {
		return rs, re
	}
	if rq.ParentRequestId() != nil || rq.IsCompositeRequest() {
		return rs, re
	}

	// Only if upstream complained about large requests, split
	// e.g. if our own eth_getLogs hook complained about large range, do NOT try to split
	isTooLarge := common.HasErrorCode(re, common.ErrCodeEndpointRequestTooLarge)
	if !isTooLarge {
		// Also accept JsonRpcExceptionInternal with normalized code EvmLargeRange (-32012)
		var jre *common.ErrJsonRpcExceptionInternal
		if errors.As(re, &jre) {
			if jre.NormalizedCode() == common.JsonRpcErrorEvmLargeRange {
				isTooLarge = true
			}
		}
	}
	if !isTooLarge {
		return rs, re
	}

	// Split by range/addresses/topics
	subs, err := splitEthGetLogsRequest(rq)
	if err != nil || len(subs) == 0 {
		return rs, re
	}

	rq.SetCompositeType(common.CompositeTypeLogsSplitOnError)
	skipCacheRead := ""
	if dirs := rq.Directives(); dirs != nil {
		skipCacheRead = dirs.SkipCacheRead
	}
	merged, fromCache, err := executeGetLogsSubRequests(ctx, n, rq, subs, skipCacheRead, "")
	if err != nil {
		var respTooLarge *common.ErrEndpointResponseTooLarge
		if errors.As(err, &respTooLarge) {
			if rs != nil {
				rs.Release()
			}
			return nil, respTooLarge
		}
		if common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedResponseSize) {
			if rs != nil {
				rs.Release()
			}
			return nil, err
		}
		return rs, re
	}
	if rs != nil {
		go rs.Release()
	}
	return common.NewNormalizedResponse().WithRequest(rq).WithJsonRpcResponse(merged).SetFromCache(fromCache).SetSource(common.SourceSplit), nil
}

type GetLogsMultiResponseWriter struct {
	mu        sync.RWMutex
	responses []*common.JsonRpcResponse
	released  bool
}

func NewGetLogsMultiResponseWriter(responses []*common.JsonRpcResponse) *GetLogsMultiResponseWriter {
	return &GetLogsMultiResponseWriter{
		responses: responses,
	}
}

func (g *GetLogsMultiResponseWriter) WriteTo(w io.Writer, trimSides bool) (n int64, err error) {
	g.mu.RLock()
	responses := g.responses
	g.mu.RUnlock()

	// Write opening bracket
	if !trimSides {
		nn, err := w.Write([]byte{'['})
		if err != nil {
			return int64(nn), err
		}
		n += int64(nn)
	}

	first := true
	for _, response := range responses {
		if response == nil || !response.HasNonEmptyArrayResult() {
			continue // Skip empty or malformed non-array results before trimming brackets
		}

		if !first {
			// Write comma separator
			nn, err := w.Write([]byte{','})
			if err != nil {
				return n + int64(nn), err
			}
			n += int64(nn)
		}
		first = false

		// Write the inner content, skipping the outer brackets
		nw, err := response.WriteResultTo(w, true)
		if err != nil {
			return n + nw, err
		}
		n += nw
	}

	if !trimSides {
		// Write closing bracket
		nn, err := w.Write([]byte{']'})
		if err != nil {
			return n + int64(nn), err
		}
		n += int64(nn)
	}

	return n, nil
}

func (g *GetLogsMultiResponseWriter) IsEmptyArray() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()

	if len(g.responses) == 0 {
		return true
	}

	for _, response := range g.responses {
		if response == nil {
			continue
		}
		if response.HasNonEmptyArrayResult() {
			return false
		}
	}

	return true
}

func (g *GetLogsMultiResponseWriter) Size(ctx ...context.Context) (int, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	size := 0
	for _, response := range g.responses {
		s, err := response.Size(ctx...)
		if err != nil {
			return 0, err
		}
		size += s
	}
	return size, nil
}

// Release frees memory retained by sub-responses.
// This method should be called when the writer is no longer needed.
func (g *GetLogsMultiResponseWriter) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.released {
		return
	}

	for _, r := range g.responses {
		if r != nil {
			r.Free()
		}
	}
	g.responses = nil
	g.released = true
}

type ethGetLogsSubRequest struct {
	fromBlock int64
	toBlock   int64
	blockHash string
	address   interface{}
	topics    interface{}
}

func splitEthGetLogsRequest(r *common.NormalizedRequest) ([]ethGetLogsSubRequest, error) {
	jrq, err := r.JsonRpcRequest()
	if err != nil {
		return nil, err
	}
	jrq.RLock()
	defer jrq.RUnlock()

	if len(jrq.Params) < 1 {
		return nil, fmt.Errorf("invalid params length")
	}

	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid filter format")
	}

	var (
		fb, tb    int64
		blockHash string
	)
	if bh, ok := filter["blockHash"].(string); ok && bh != "" {
		blockHash = bh
	} else {
		fb, tb, err = extractBlockRange(filter)
		if err != nil {
			return nil, err
		}
	}

	n := r.Network()

	// First try splitting by block range (only applicable to numbered ranges).
	if blockHash == "" {
		blockRange := tb - fb + 1
		if blockRange > 1 {
			if n != nil {
				telemetry.MetricNetworkEvmGetLogsForcedSplits.WithLabelValues(
					n.ProjectId(),
					n.Label(),
					"block_range",
					r.UserId(),
					r.AgentName(),
				).Inc()
			}
			mid := fb + (blockRange / 2)
			return []ethGetLogsSubRequest{
				{fromBlock: fb, toBlock: mid - 1, address: filter["address"], topics: filter["topics"]},
				{fromBlock: mid, toBlock: tb, address: filter["address"], topics: filter["topics"]},
			}, nil
		}
	}

	// If single block (numbered or EIP-234 blockHash), try splitting by unique normalized addresses
	if rawAddresses, ok := filter["address"].([]interface{}); ok && len(rawAddresses) > 1 {
		addresses := uniqueNormalizedHexValues(rawAddresses)
		if len(addresses) > 1 {
			mid := len(addresses) / 2
			if n != nil {
				telemetry.MetricNetworkEvmGetLogsForcedSplits.WithLabelValues(
					n.ProjectId(),
					n.Label(),
					"addresses",
					r.UserId(),
					r.AgentName(),
				).Inc()
			}
			return []ethGetLogsSubRequest{
				{fromBlock: fb, toBlock: tb, blockHash: blockHash, address: addresses[:mid], topics: filter["topics"]},
				{fromBlock: fb, toBlock: tb, blockHash: blockHash, address: addresses[mid:], topics: filter["topics"]},
			}, nil
		}
	}

	// If single address or no address, try splitting only topics[0] when it is an OR list of unique normalized values
	if topics, ok := filter["topics"].([]interface{}); ok && len(topics) > 0 {
		if rawT0, ok := topics[0].([]interface{}); ok && len(rawT0) > 1 {
			t0arr := uniqueNormalizedHexValues(rawT0)
			if len(t0arr) > 1 {
				mid := len(t0arr) / 2
				if n != nil {
					telemetry.MetricNetworkEvmGetLogsForcedSplits.WithLabelValues(
						n.ProjectId(),
						n.Label(),
						"topics0",
						r.UserId(),
						r.AgentName(),
					).Inc()
				}
				leftTopics := make([]interface{}, len(topics))
				copy(leftTopics, topics)
				rightTopics := make([]interface{}, len(topics))
				copy(rightTopics, topics)
				leftTopics[0] = append([]interface{}(nil), t0arr[:mid]...)
				rightTopics[0] = append([]interface{}(nil), t0arr[mid:]...)
				return []ethGetLogsSubRequest{
					{fromBlock: fb, toBlock: tb, blockHash: blockHash, address: filter["address"], topics: leftTopics},
					{fromBlock: fb, toBlock: tb, blockHash: blockHash, address: filter["address"], topics: rightTopics},
				}, nil
			}
		}
	}

	return nil, fmt.Errorf("request cannot be split further")
}

// uniqueNormalizedHexValues returns the case-insensitive unique string elements
// of raw in first-seen order (normalized to lowercase) so address and topic0
// split children form disjoint partitions without emitting duplicate logs.
func uniqueNormalizedHexValues(raw []interface{}) []interface{} {
	seen := make(map[string]struct{}, len(raw))
	out := make([]interface{}, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			out = append(out, item)
			continue
		}
		norm := strings.ToLower(strings.TrimSpace(s))
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func extractBlockRange(filter map[string]interface{}) (fromBlock, toBlock int64, err error) {
	fb, ok := filter["fromBlock"].(string)
	if !ok || !strings.HasPrefix(fb, "0x") {
		return 0, 0, fmt.Errorf("invalid fromBlock")
	}
	fromBlock, err = strconv.ParseInt(fb, 0, 64)
	if err != nil {
		return 0, 0, err
	}

	tb, ok := filter["toBlock"].(string)
	if !ok || !strings.HasPrefix(tb, "0x") {
		return 0, 0, fmt.Errorf("invalid toBlock")
	}
	toBlock, err = strconv.ParseInt(tb, 0, 64)
	if err != nil {
		return 0, 0, err
	}

	return fromBlock, toBlock, nil
}

// executeGetLogsSubRequests runs the pieces through the network and merges
// them in order. A non-empty pin is the id of the one upstream every piece
// goes to.
func executeGetLogsSubRequests(ctx context.Context, n common.Network, r *common.NormalizedRequest, subRequests []ethGetLogsSubRequest, skipCacheRead string, pin string) (*common.JsonRpcResponse, bool, error) {
	return executeGetLogsSubRequestsWithBulkhead(ctx, n, r, subRequests, skipCacheRead, pin, true)
}

func executeGetLogsSubRequestsWithBulkhead(ctx context.Context, n common.Network, r *common.NormalizedRequest, subRequests []ethGetLogsSubRequest, skipCacheRead string, pin string, useNetBulkhead bool) (*common.JsonRpcResponse, bool, error) {
	logger := n.Logger().With().Str("method", "eth_getLogs").Interface("id", r.ID()).Logger()

	wg := sync.WaitGroup{}
	// Preserve sub-request order for deterministic merged output
	responses := make([]*common.JsonRpcResponse, len(subRequests))
	fromCacheSr := make([]bool, len(subRequests))
	errs := make([]error, 0)
	mu := sync.Mutex{}

	// Use network-level concurrency configuration for split sub-requests
	concurrency := 10
	if cfg := n.Config(); cfg != nil && cfg.Evm != nil && cfg.Evm.GetLogsSplitConcurrency > 0 {
		concurrency = cfg.Evm.GetLogsSplitConcurrency
	}
	semaphore := make(chan struct{}, concurrency)
	var gate *splitGate
	if useNetBulkhead {
		networkCap := 0
		if cfg := n.Config(); cfg != nil && cfg.Evm != nil {
			networkCap = cfg.Evm.GetLogsSplitNetworkConcurrency
		}
		gate = getNetworkSplitGate(n, "eth_getLogs", networkSplitConcurrency(concurrency, networkCap))
	}

	// Bound the MERGED response, not the pieces. Splitting exists to get past an
	// upstream's per-request limits, so past this point nothing else bounds what one
	// client request can make the proxy hold: the halves are fetched concurrently and
	// merged whole. Cancel the rest of the fan-out the moment the running total crosses
	// the budget, so the in-flight sub-requests do not materialise either — checking only
	// after wg.Wait() would let every one of them land first, which is the failure this
	// budget exists to prevent. Zero keeps the historical unbounded behaviour.
	var maxResponseBytes int64
	if cfg := n.Config(); cfg != nil && cfg.Evm != nil {
		maxResponseBytes = cfg.Evm.GetLogsMaxResponseBytes
	}
	var totalBytes atomic.Int64
	var sizeExceeded atomic.Bool
	subCtx, cancelSubRequests := context.WithCancel(ctx)
	defer cancelSubRequests()

	for idx, sr := range subRequests {
		slotCtx, releaseSlot, slotErr := acquireSplitSlot(subCtx, semaphore, gate, r)
		if slotErr != nil {
			mu.Lock()
			errs = append(errs, slotErr)
			mu.Unlock()
			break
		}
		wg.Add(1)
		go func(req ethGetLogsSubRequest, i int, runCtx context.Context, release func()) {
			defer wg.Done()
			defer release()

			var srq *common.JsonRpcRequest
			var err error
			if req.blockHash != "" {
				srq, err = buildGetLogsByBlockHashRequest(req.blockHash, req.address, req.topics)
			} else {
				srq, err = BuildGetLogsRequest(req.fromBlock, req.toBlock, req.address, req.topics)
			}
			logger.Debug().
				Object("request", srq).
				Msg("executing eth_getLogs sub-request")

			if err != nil {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, err)
				mu.Unlock()
				return
			}

			sbnrq := common.NewNormalizedRequestFromJsonRpcRequest(srq)
			dr := r.Directives().Clone()
			dr.SkipCacheRead = skipCacheRead
			if pin != "" {
				dr.UseUpstream = pin
			}
			sbnrq.SetDirectives(dr)
			sbnrq.SetNetwork(n)
			sbnrq.SetParentRequestId(r.ID())

			// Copy HTTP context (headers, query parameters, user) for proper metrics tracking
			sbnrq.CopyHttpContextFrom(r)
			// Roll every split child's upstream attempts (and any recursive
			// splits) into the parent request's ExecState without changing
			// X-ERPC-Billable so cost headers/frames attribute split credits.
			defer r.ExecState().RecordSubrequest("eth_getLogs", false, sbnrq.ExecState())

			rs, re := n.Forward(runCtx, sbnrq)
			if re != nil {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, re)
				mu.Unlock()
				return
			}

			jrr, err := rs.JsonRpcResponse(ctx)
			if err != nil {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, err)
				mu.Unlock()
				rs.Release()
				return
			}

			if jrr == nil {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, fmt.Errorf("unexpected empty json-rpc response %v", rs))
				mu.Unlock()
				rs.Release()
				return
			}

			if jrr.Error != nil {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, jrr.Error)
				mu.Unlock()
				rs.Release()
				return
			}

			// Validate array shape before counting this split child as successful:
			// preserve intentional JSON null compatibility, while rejecting any
			// malformed non-array or missing result (e.g. `"0x"`, `{}`, `""`,
			// `123`, or omitted result) instead of serving a partial range.
			if !jrr.IsArrayResult() && !jrr.IsNullResult() {
				mu.Lock()
				telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitFailure,
					n.ProjectId(),
					n.Label(),
					r.UserId(),
					r.AgentName(),
				).Inc()
				errs = append(errs, fmt.Errorf("unexpected non-array eth_getLogs split result: %s", jrr.GetResultString()))
				mu.Unlock()
				rs.Release()
				return
			}

			// Check the budget BEFORE Clone(): the clone is a second copy of the
			// same bytes, so a piece that already blows the budget must not be
			// duplicated on its way to being discarded.
			if maxResponseBytes > 0 {
				if sz, szErr := jrr.Size(ctx); szErr == nil && sz > 0 {
					if totalBytes.Add(int64(sz)) > maxResponseBytes {
						sizeExceeded.Store(true)
						cancelSubRequests()
						rs.Release()
						return
					}
				}
			}

			mu.Lock()
			telemetry.CounterHandle(telemetry.MetricNetworkEvmGetLogsSplitSuccess,
				n.ProjectId(),
				n.Label(),
				r.UserId(),
				r.AgentName(),
			).Inc()
			jrrc, err := jrr.Clone()
			if err != nil {
				errs = append(errs, err)
				mu.Unlock()
				rs.Release()
				return
			}
			responses[i] = jrrc
			fromCacheSr[i] = rs.FromCache()
			mu.Unlock()
			rs.Release()
		}(sr, idx, slotCtx, releaseSlot)
	}
	wg.Wait()

	// Ahead of len(errs): cancelling the fan-out makes the remaining sub-requests fail
	// with context.Canceled, and the client needs the reason, not the consequence.
	if sizeExceeded.Load() {
		return nil, false, common.NewErrGetLogsExceededMaxAllowedResponseSize(totalBytes.Load(), maxResponseBytes)
	}

	if len(errs) > 0 {
		return nil, false, errors.Join(errs...)
	}

	mergedResponse := mergeEthGetLogsResults(responses)
	jrq, _ := r.JsonRpcRequest()
	err := mergedResponse.SetID(jrq.ID)
	if err != nil {
		return nil, false, err
	}

	return mergedResponse, !slices.Contains(fromCacheSr, false), nil
}

func mergeEthGetLogsResults(responses []*common.JsonRpcResponse) *common.JsonRpcResponse {
	writer := NewGetLogsMultiResponseWriter(responses)
	jrr := &common.JsonRpcResponse{}
	jrr.SetResultWriter(writer)
	return jrr
}
