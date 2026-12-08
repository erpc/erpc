package evm

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/erpc/erpc/common"
)

// GetLogsRangeMemory is an optional interface implemented by Network to remember
// per-upstream eth_getLogs block-range limits learned from deterministic
// range-limit rejections. Remembering the cap lets upstreamPreForward_eth_getLogs
// pre-split subsequent requests to that upstream directly instead of repeating
// wasted oversized probes and recursive binary splits.
type GetLogsRangeMemory interface {
	LearnedGetLogsMaxRange(upstreamId string) int64
	NoteGetLogsRangeLimit(upstreamId string, maxBlocks int64)
}

var (
	// Ordered from most specific to most general so explicit vendor block caps
	// are extracted directly when present in a deterministic range-limit error.
	rangeCapPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)maximum\s+([0-9][0-9,_]*)\s+blocks?\s+distance`),
		regexp.MustCompile(`(?i)maximum\s+allowed\s+number\s+of\s+requested\s+blocks\s+is\s+([0-9][0-9,_]*)`),
		regexp.MustCompile(`(?i)(?:narrow\s+your\s+filter|server\s+limit|allowed\s+limit)\s*[:=]\s*([0-9][0-9,_]*)`),
		regexp.MustCompile(`(?i)>\s*([0-9][0-9,_]*)\s*\)`),
		regexp.MustCompile(`(?i)([0-9][0-9,_]*)\s+block\s+range`),
		regexp.MustCompile(`(?i)(?:max(?:imum)?\s+(?:block\s+)?range|max\s+is|limit(?:ed)?(?:\s+the\s+query)?\s+to(?:\s+a)?|up\s+to(?:\s+a)?|block\s+range\s+exceeds(?:\s+max(?:imum)?(?:\s+of)?)?|exceeds(?:\s+the)?\s+(?:max(?:imum)?\s+)?(?:block\s+)?range(?:\s+of)?|logs\s+over\s+more\s+than)\s*[:=]?\s*([0-9][0-9,_]*)`),
	}

	// Messages that reflect log density, response byte size, or filter/address
	// cardinality rather than a fixed upstream block-range limit. Learning a
	// per-upstream block cap from these would over-split sparse queries.
	nonBlockRangeTooLargeSubstrings = []string{
		"returned more than",
		"exceeds max results",
		"too many results",
		"response size should not",
		"response too large",
		"is too big",
		"try paginating",
		"try with this block range",
		"this block range should work",
		"exceeded max allowed addresses",
		"addresses or topics",
		"specify less number of address",
		"filters",
		"query exceeds limit",
	}

	// Deterministic block-range limit phrases normalized in error_normalizer.go.
	blockRangeLimitSubstrings = []string{
		"block range exceeds",
		"block range is too wide",
		"max block range",
		"maximum block range",
		"max range",
		"range limit exceeded",
		"range too large",
		"range is too large",
		"exceeds the range",
		"too large, max is",
		"limit the query to",
		"eth_getlogs is limited",
		"blocks distance",
		"number of requested blocks",
		"logs over more",
	}
)

// effectiveGetLogsSplitThreshold returns the tightest positive block-range split
// threshold for u, taking the minimum of u's static config threshold and any
// active learned cap on n.
//
// When u has a non-positive static GetLogsAutoSplittingRangeThreshold (proactive
// splitting explicitly disabled / reactive-only mode), this returns 0 so learned
// caps never silently re-enable proactive splitting.
func effectiveGetLogsSplitThreshold(n common.Network, u common.Upstream) int64 {
	if u == nil {
		return 0
	}
	staticThreshold := int64(0)
	if ucfg := u.Config(); ucfg != nil && ucfg.Evm != nil {
		staticThreshold = ucfg.Evm.GetLogsAutoSplittingRangeThreshold
	}
	if staticThreshold <= 0 {
		return 0
	}
	threshold := staticThreshold
	if mem, ok := n.(GetLogsRangeMemory); ok && mem != nil {
		if learned := mem.LearnedGetLogsMaxRange(u.Id()); learned > 0 && learned < threshold {
			threshold = learned
		}
	}
	return threshold
}

// isRequestTooLargeRangeError reports whether err is a deterministic upstream
// block-range limit rejection (as opposed to log-density, response-size, or
// address/topic-count rejections).
func parseBlockRangeLimitFromError(err error, attemptedRange int64) (int64, bool) {
	if err == nil || attemptedRange <= 1 {
		return 0, false
	}

	isTooLarge := common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge)
	if !isTooLarge {
		var jre *common.ErrJsonRpcExceptionInternal
		if errors.As(err, &jre) && jre.NormalizedCode() == common.JsonRpcErrorEvmLargeRange {
			isTooLarge = true
		}
	}
	if !isTooLarge {
		return 0, false
	}

	// Reject explicit EvmAddressesTooLarge errors immediately.
	if se, ok := err.(common.StandardError); ok {
		if complaint, ok := se.DeepSearch("complaint").(string); ok && complaint == string(common.EvmAddressesTooLarge) {
			return 0, false
		}
	}

	msg := err.Error()
	ml := strings.ToLower(msg)
	for _, skip := range nonBlockRangeTooLargeSubstrings {
		if strings.Contains(ml, skip) {
			return 0, false
		}
	}

	matchedRangePhrase := false
	for _, phrase := range blockRangeLimitSubstrings {
		if strings.Contains(ml, phrase) {
			matchedRangePhrase = true
			break
		}
	}
	if !matchedRangePhrase {
		return 0, false
	}

	for _, re := range rangeCapPatterns {
		m := re.FindStringSubmatch(msg)
		if len(m) < 2 {
			continue
		}
		clean := strings.ReplaceAll(strings.ReplaceAll(m[1], ",", ""), "_", "")
		val, convErr := strconv.ParseInt(clean, 10, 64)
		if convErr == nil && val >= 1 {
			// An explicit cap at or above attemptedRange does not explain why
			// attemptedRange was rejected, so do not guess a tighter cap.
			if val >= attemptedRange {
				return 0, false
			}
			return val, true
		}
	}

	// Deterministic block-range refusal without a parseable numeric limit:
	// halve the rejected range so subsequent calls converge without repeating
	// the failed width.
	half := attemptedRange / 2
	if half < 1 {
		half = 1
	}
	return half, true
}

// networkHasGetLogsConsensusPolicy reports whether n configures any consensus
// policy whose method matcher can match eth_getLogs (regardless of finality).
func networkHasGetLogsConsensusPolicy(n common.Network) bool {
	if n == nil || n.Config() == nil {
		return false
	}
	for _, fs := range n.Config().Failsafe {
		if fs == nil || fs.Consensus == nil {
			continue
		}
		if fs.MatchMethod == "" || fs.MatchMethod == "*" {
			return true
		}
		if matched, _ := common.WildcardMatch(fs.MatchMethod, "eth_getLogs"); matched {
			return true
		}
	}
	return false
}

// noteUpstreamGetLogsRangeLimit inspects a failed eth_getLogs upstream attempt
// and, if the rejection is a deterministic block-range limit, records the cap
// in n's GetLogsRangeMemory for u. Upstreams with proactive splitting disabled
// (GetLogsAutoSplittingRangeThreshold <= 0), consensus requests, and networks
// that configure any eth_getLogs consensus policy never learn a cap.
func noteUpstreamGetLogsRangeLimit(ctx context.Context, n common.Network, u common.Upstream, rq *common.NormalizedRequest, re error) {
	if re == nil || rq == nil || u == nil {
		return
	}
	if common.RunsConsensus(n, ctx, rq) || networkHasGetLogsConsensusPolicy(n) {
		return
	}
	if ucfg := u.Config(); ucfg == nil || ucfg.Evm == nil || ucfg.Evm.GetLogsAutoSplittingRangeThreshold <= 0 {
		return
	}
	mem, ok := n.(GetLogsRangeMemory)
	if !ok || mem == nil {
		return
	}
	jrq, err := rq.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return
	}
	jrq.RLock()
	if len(jrq.Params) < 1 {
		jrq.RUnlock()
		return
	}
	filter, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		jrq.RUnlock()
		return
	}
	if bh, ok := filter["blockHash"].(string); ok && bh != "" {
		jrq.RUnlock()
		return
	}
	fb := rangeBound(filter, "fromBlock")
	tb := rangeBound(filter, "toBlock")
	sentAsTag := rangeSentAsTag(filter)
	jrq.RUnlock()
	if sentAsTag {
		return
	}
	fromHex, fromBlock := resolveBlockTagForGetLogs(ctx, n, fb)
	toHex, toBlock := resolveBlockTagForGetLogs(ctx, n, tb)
	if fromHex == "" || toHex == "" || toBlock < fromBlock {
		return
	}
	attemptedRange := toBlock - fromBlock + 1
	if limit, ok := parseBlockRangeLimitFromError(re, attemptedRange); ok {
		mem.NoteGetLogsRangeLimit(u.Id(), limit)
	}
}
