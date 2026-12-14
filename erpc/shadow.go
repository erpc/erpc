/* #nosec G404 */
package erpc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"math/rand/v2"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/upstream"
)

// shadowTargets picks the shadow upstreams that mirror a request for method:
// those that allow the method and win their sample roll. It runs in the
// client's request path before the response is parsed and cloned, so a
// request no shadow takes costs neither; nil when none does.
func (p *PreparedProject) shadowTargets(network *Network, origReq *common.NormalizedRequest, method string, shadowUpstreams []*upstream.Upstream) []*upstream.Upstream {
	// Single-dispatch / non-retryable write methods (e.g. Solana requestAirdrop,
	// EVM eth_sendTransaction and stateful filter creation) and network-configured
	// stateful methods (e.g. eth_uninstallFilter, eth_getFilterChanges) must never
	// be replayed to shadow upstreams — even on a primary timeout after dispatch —
	// because replaying them can broadcast twice or mutate an unrelated backend
	// filter. A signed transaction broadcast (EVM eth_sendRawTransaction, Solana
	// sendTransaction / sendRawTransaction) is the same transaction wherever it
	// lands, so it reaches only the shadows that ask for it (shadow.txBroadcasts)
	// and match any explicit UseUpstream selector on the request.
	if svm.IsSingleDispatchWriteMethod(method) || evm.IsNonRetryableWriteMethod(method) {
		return nil
	}
	txBroadcast := common.IsTxBroadcastMethod(method)
	var useUpstream string
	if txBroadcast && origReq != nil {
		if dirs := origReq.Directives(); dirs != nil {
			useUpstream = dirs.UseUpstream
		}
	}
	for _, sm := range common.DefaultStatefulMethodNames {
		if strings.EqualFold(method, sm) {
			return nil
		}
	}
	if network != nil && network.cfg != nil && network.cfg.Methods != nil {
		if mc := network.cfg.Methods.FindMethodConfig(method); mc != nil && mc.Stateful {
			return nil
		}
	}
	var targets []*upstream.Upstream
	for _, ups := range shadowUpstreams {
		if txBroadcast {
			if !ups.Config().Shadow.TxBroadcasts {
				continue
			}
			if useUpstream != "" {
				match, err := common.UpstreamMatchesSelector(useUpstream, ups)
				if err != nil || !match {
					continue
				}
			}
		}
		allowed, err := ups.ShouldHandleMethod(method)
		if err != nil {
			p.Logger.Error().Err(err).Msg("failed to check if method is allowed for shadow upstream")
			continue
		}
		if !allowed {
			p.Logger.Debug().Str("method", method).Str("upstreamId", ups.Id()).Msg("method not allowed for shadow upstream")
			continue
		}
		if sampleRate := ups.Config().Shadow.SampleRate; sampleRate != nil && *sampleRate < 1.0 && rand.Float64() >= *sampleRate {
			p.Logger.Debug().
				Str("method", method).
				Str("upstreamId", ups.Id()).
				Float64("sampleRate", *sampleRate).
				Msg("shadow request skipped due to sampling")
			continue
		}
		targets = append(targets, ups)
	}
	return targets
}

// executeShadowRequests mirrors origReq to each of shadowUpstreams, comparing
// the shadow outcome against the primary resp (or primaryErr when primary
// failed with a non-client error). Every mirrored request emits
// MetricShadowPresenceTransitionTotal (primary_presence -> shadow_presence) so
// shadow deployments can evaluate old-vs-new correctness directly.
func (p *PreparedProject) executeShadowRequests(
	ctx context.Context,
	network *Network,
	shadowUpstreams []*upstream.Upstream,
	origReq *common.NormalizedRequest,
	resp *common.NormalizedResponse,
	primaryErr error,
	primaryFinality common.DataFinalityState,
) {
	defer func() {
		if r := recover(); r != nil {
			p.Logger.Error().Msgf("panic while executing shadow requests: %v", r)
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
				"shadow-upstreams",
				fmt.Sprintf("network:%s", network.Label()),
				common.ErrorFingerprint(r),
			).Inc()
		}
	}()
	if (resp == nil && primaryErr == nil) || len(shadowUpstreams) == 0 {
		return
	}

	if origReq == nil && resp != nil {
		origReq = resp.Request()
	}
	if origReq == nil {
		return
	}

	method, _ := origReq.Method()
	if common.IsTxBroadcastMethod(method) && (resp == nil || primaryErr != nil) {
		return
	}

	var (
		originalSize       int
		pinHeight          int64
		primaryPresence    = common.ShadowPresenceError
		primaryEnvelopeErr bool
	)
	if resp != nil {
		resp.RLockWithTrace(ctx)
		var err error
		originalSize, err = resp.Size(ctx)
		if err != nil {
			resp.RUnlock()
			p.Logger.Error().Err(err).Msg("failed to compute size for original response while executing shadow requests")
			return
		}
		if jrr, jerr := resp.JsonRpcResponse(ctx); jerr == nil && jrr != nil && jrr.Error != nil {
			primaryEnvelopeErr = true
			primaryPresence = common.ShadowPresenceError
		} else {
			primaryPresence = resp.ResultPresence(ctx).String()
		}
		resp.RUnlock()
		if common.IsTxBroadcastMethod(method) && primaryEnvelopeErr {
			return
		}
		if primaryFinality == common.DataFinalityStateUnknown {
			if pf := resp.Finality(ctx); pf != common.DataFinalityStateUnknown {
				primaryFinality = pf
			}
		}

		// The block the primary was sent, read once at mirror entry, for the
		// PinBlockTag rewrite below: the answer's own number, else the number
		// its "latest" was sent as (spec §7).
		var ok bool
		pinHeight, ok = resp.EvmBlockNumber().(int64)
		if !ok || pinHeight <= 0 {
			pinHeight = evm.LatestSentAs(ctx, origReq, resp.Upstream())
		}
	} else if network.Architecture() == common.ArchitectureEvm {
		// On a primary error, use ONLY a height the primary actually sent on
		// the wire: an interpolated latest-tag height (TagBlockNumber) or an
		// explicit WithWireParams PinLatestTag height (EvmWirePinHeight).
		// Never infer a pin from the network head when the tag was left as
		// "latest" (e.g. translateLatestTag: false or skipInterpolation: true):
		// pin-required shadow targets skip the error sample below when unknown.
		if evm.RequestBlockTag(ctx, origReq) == "latest" {
			if n := evm.TagBlockNumber(ctx, origReq); n > 0 {
				pinHeight = n
			}
		}
		if pinHeight <= 0 {
			pinHeight = origReq.EvmWirePinHeight()
		}
	}
	finalityLabel := primaryFinality.String()

	// Fire shadow requests concurrently
	for _, ups := range shadowUpstreams {
		// Block availability, same question the real routing path asks.
		//
		// Shadow used to mirror EVERY sampled request regardless of whether
		// the upstream could possibly hold the block, so a recent-only
		// upstream — `maxAvailableRecentBlocks`, or an explicit
		// `blockAvailability` bound — was still sent archive-depth traffic
		// it can only refuse. Observed on a recent-window replica: requests
		// for 2022 blocks against a node whose window starts millions of
		// blocks later, at several per second, every one of them a
		// guaranteed error that then reads as a shadow "mismatch".
		//
		// That is noise in both directions: it burns the shadow upstream's
		// capacity on work it cannot do, and it pollutes the comparison the
		// shadow exists to produce.
		//
		// Fails OPEN, exactly like the real path: a tag (`latest`), an
		// unparseable ref, a non-EVM upstream or an errored assertion all
		// mirror as before. Only a CONCRETE height the upstream states it
		// does not have is skipped.
		if _, blockNumber, err := evm.ExtractBlockReferenceFromRequest(ctx, origReq); err == nil && blockNumber > 0 {
			available, err := ups.EvmAssertBlockAvailability(ctx, method, common.AvailbilityConfidenceBlockHead, false, blockNumber)
			if err == nil && !available {
				p.Logger.Debug().
					Str("method", method).
					Str("upstreamId", ups.Id()).
					Int64("blockNumber", blockNumber).
					Msg("shadow request skipped: block outside the upstream's available range")
				continue
			}
		}

		ups := ups // capture loop variable
		go func() {
			ctx, cancel := context.WithCancel(p.networksRegistry.appCtx)
			defer cancel()

			shadowCtx, span := common.StartDetailSpan(ctx, "Project.executeShadowRequest")
			defer span.End()

			// Mirror the parsed request, never the raw body: parsing clears the
			// body, and the parsed params are what the primary was sent (with
			// "latest" already translated where the network translates it).
			jrq, errReq := origReq.JsonRpcRequest(shadowCtx)
			if errReq != nil {
				p.Logger.Error().Err(errReq).Msg("failed to clone json-rpc request for shadow upstream")
				return
			}
			mirrored := jrq.Clone()

			// Pin a "latest" selector to the primary's height
			// (ShadowUpstreamConfig.PinBlockTag): the shadow runs
			// wall-clock-later and would evaluate the tag at a different head,
			// so any read of volatile state diverges by construction and
			// reports a mismatch that says nothing about correctness.
			if shadowCfg := ups.Config().Shadow; shadowCfg != nil && shadowCfg.PinBlockTag {
				if pinHeight > 0 {
					mirrored.Params, _ = evm.PinLatestParams(mirrored.Method, mirrored.Params, pinHeight)
				} else if resp == nil && network.Architecture() == common.ArchitectureEvm {
					// On a primary error, never compare an unpinned "latest" shadow
					// call when the shadow requires block-tag pinning and the primary
					// evaluation height is unknown.
					if _, wouldPin := evm.PinLatestParams(mirrored.Method, mirrored.Params, 1); wouldPin {
						return
					}
				}
			}

			shadowReq := common.NewNormalizedRequestFromJsonRpcRequest(mirrored)
			if dirs := origReq.Directives(); dirs != nil {
				shadowReq.SetDirectives(dirs.Clone())
			}
			// HTTP context (headers, query parameters, user) for metrics.
			shadowReq.CopyHttpContextFrom(origReq)
			shadowReq.SetNetwork(origReq.Network())

			// Execute the request against the shadow upstream (do bypass exclusion because we have to enforce method exclusion locally here - to ignore the shadow flag checking)
			shadowResp, errForward := ups.Forward(shadowCtx, shadowReq, true, false)
			// An EXECUTION EXCEPTION is an answer, not a failure.
			//
			// A revert or an EVM halt (out of gas, invalid opcode,
			// insufficient funds) means the shadow upstream ran the call
			// and reached a verdict. Scoring that as a shadow ERROR
			// conflates "this upstream is broken" with "this contract
			// reverts", and the second is a correct answer every upstream
			// agrees on. Measured 2026-08-20: an upstream whose real
			// failure rate was 0.01% read as 7% because its halts were
			// counted here.
			//
			// So it is COMPARED instead. The primary's own JSON-RPC
			// envelope carries its error, so the two verdicts can be put
			// side by side: both reverted is identical, one reverting and
			// the other returning is a genuine mismatch worth seeing.
			if errForward != nil && common.HasErrorCode(errForward, common.ErrCodeEndpointExecutionException) {
				telemetry.CounterHandle(telemetry.MetricShadowPresenceTransitionTotal,
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finalityLabel,
					primaryPresence,
					common.ShadowPresenceError,
				).Inc()
				var primaryExecErr error
				if resp != nil && primaryEnvelopeErr {
					if jrr, jerr := resp.JsonRpcResponse(ctx); jerr == nil && jrr != nil && jrr.Error != nil {
						if network.Architecture() == common.ArchitectureEvm {
							if evmErr := evm.ExtractJsonRpcError(&http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, resp, jrr, nil); evmErr != nil && common.HasErrorCode(evmErr, common.ErrCodeEndpointExecutionException) {
								primaryExecErr = evmErr
							}
						}
					}
				} else if primaryErr != nil && common.HasErrorCode(primaryErr, common.ErrCodeEndpointExecutionException) {
					primaryExecErr = primaryErr
				}
				pCode, pData, pExecOk := executionExceptionVerdict(primaryExecErr)
				sCode, sData, sExecOk := executionExceptionVerdict(errForward)
				sameExecutionVerdict := pExecOk && sExecOk && pCode == sCode && pData == sData
				if sameExecutionVerdict {
					telemetry.MetricShadowResponseIdenticalTotal.WithLabelValues(
						p.Config.Id,
						ups.VendorName(),
						network.Label(),
						ups.Id(),
						method,
					).Inc()
					p.Logger.Trace().
						Str("component", "shadowTraffic").
						Str("networkId", network.Id()).
						Str("upstreamId", ups.Id()).
						Str("method", method).
						Msg("shadow and primary both reached the same execution verdict")
				} else if resp == nil || primaryEnvelopeErr {
					// Primary failed with a non-execution error (e.g. 503/timeout or a
					// staticResponses JSON-RPC -32603 error envelope) or with a distinct
					// execution verdict (e.g. insufficient funds -32003 vs revert 3, or
					// different revert data): error -> error is already recorded in
					// MetricShadowPresenceTransitionTotal, so neither count it as an
					// identical verdict nor as a result-versus-revert mismatch.
					p.Logger.Debug().
						Err(errForward).
						AnErr("primaryErr", primaryErr).
						Str("component", "shadowTraffic").
						Str("networkId", network.Id()).
						Str("upstreamId", ups.Id()).
						Str("method", method).
						Str("primaryPresence", primaryPresence).
						Str("shadowPresence", common.ShadowPresenceError).
						Object("request", shadowReq).
						Msg("shadow execution verdict differed from primary error")
				} else {
					telemetry.MetricShadowResponseMismatchTotal.WithLabelValues(
						p.Config.Id,
						ups.VendorName(),
						network.Label(),
						ups.Id(),
						method,
						finalityLabel,
						"false",
						"false",
					).Inc()
					p.Logger.Warn().Err(errForward).
						Str("component", "shadowTraffic").
						Str("networkId", network.Id()).
						Str("upstreamId", ups.Id()).
						Str("method", method).
						Str("primaryPresence", primaryPresence).
						Str("shadowPresence", common.ShadowPresenceError).
						Object("request", shadowReq).
						Msg("shadow reverted but primary returned a result")
				}
				return
			}
			if errForward != nil {
				telemetry.CounterHandle(telemetry.MetricShadowPresenceTransitionTotal,
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finalityLabel,
					primaryPresence,
					common.ShadowPresenceError,
				).Inc()
				telemetry.MetricShadowResponseErrorTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					common.ErrorFingerprint(errForward),
				).Inc()
				p.Logger.Debug().Err(errForward).
					Str("component", "shadowTraffic").
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Str("primaryPresence", primaryPresence).
					Str("shadowPresence", common.ShadowPresenceError).
					Object("request", shadowReq).
					Object("response", shadowResp).
					Msg("shadow request returned error")
				return
			}

			if shadowResp == nil {
				telemetry.CounterHandle(telemetry.MetricShadowPresenceTransitionTotal,
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finalityLabel,
					primaryPresence,
					common.ShadowPresenceError,
				).Inc()
				telemetry.MetricShadowResponseErrorTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					"nil_response",
				).Inc()
				p.Logger.Debug().
					Str("component", "shadowTraffic").
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Str("primaryPresence", primaryPresence).
					Str("shadowPresence", common.ShadowPresenceError).
					Object("request", shadowReq).
					Object("response", shadowResp).
					Msg("shadow request returned nil response")
				return
			}
			// Apply the same client-boundary range-query compatibility rewrite
			// (null -> []) that primary already passed through in network
			// post-forward so identical upstream answers (e.g. both returning
			// null for eth_getLogs/trace_filter) compare as identical empty_set
			// rather than reporting a spurious empty_set -> absent mismatch.
			if network.Architecture() == common.ArchitectureEvm {
				if normalized, nerr := evm.NormalizeRangeAbsentResponse(shadowCtx, shadowReq, shadowResp); nerr == nil && normalized != nil {
					shadowResp = normalized
				}
			}
			defer func() {
				if shadowResp != nil {
					shadowResp.Release()
				}
			}()

			shadowEnvelopeErr := false
			if sjrr, sjerr := shadowResp.JsonRpcResponse(shadowCtx); sjerr == nil && sjrr != nil && sjrr.Error != nil {
				shadowEnvelopeErr = true
			}
			shadowPresenceLabel := common.ShadowPresenceError
			isShadowEmpty := true
			if !shadowEnvelopeErr {
				shadowPresence := shadowResp.ResultPresence(shadowCtx)
				shadowPresenceLabel = shadowPresence.String()
				isShadowEmpty = shadowPresence != common.ResultPresent
			}
			finality := finalityLabel
			if sf := shadowResp.Finality(shadowCtx); sf != common.DataFinalityStateUnknown {
				finality = sf.String()
			}
			// Always label presence transitions with primary/request finality so
			// shadow success and shadow error paths share one finality basis even
			// when the shadow node's finalized head lags behind primary.
			telemetry.CounterHandle(telemetry.MetricShadowPresenceTransitionTotal,
				p.Config.Id,
				ups.VendorName(),
				network.Label(),
				ups.Id(),
				method,
				finalityLabel,
				primaryPresence,
				shadowPresenceLabel,
			).Inc()

			// Primary failed with a non-client error (or returned a JSON-RPC error
			// envelope such as staticResponses) while shadow produced a response.
			if resp == nil || primaryEnvelopeErr {
				if shadowEnvelopeErr {
					sameErrEnvelope := false
					if resp != nil {
						pjrr, pjerr := resp.JsonRpcResponse(ctx)
						sjrr, sjerr := shadowResp.JsonRpcResponse(shadowCtx)
						if pjerr == nil && pjrr != nil && pjrr.Error != nil && sjerr == nil && sjrr != nil && sjrr.Error != nil {
							sameErrEnvelope = pjrr.Error.Code == sjrr.Error.Code &&
								normalizeExecErrorData(pjrr.Error.Data) == normalizeExecErrorData(sjrr.Error.Data)
						}
					}
					if sameErrEnvelope {
						telemetry.MetricShadowResponseIdenticalTotal.WithLabelValues(
							p.Config.Id,
							ups.VendorName(),
							network.Label(),
							ups.Id(),
							method,
						).Inc()
					}
					return
				}
				telemetry.MetricShadowResponseMismatchTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finality,
					strconv.FormatBool(isShadowEmpty),
					"true",
				).Inc()
				p.Logger.Warn().
					Str("component", "shadowTraffic").
					Str("projectId", p.Config.Id).
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Str("primaryPresence", primaryPresence).
					Str("shadowPresence", shadowPresenceLabel).
					Err(primaryErr).
					Object("request", shadowReq).
					Object("shadowResponse", shadowResp).
					Msg("shadow returned result while primary errored")
				return
			}
			if shadowEnvelopeErr {
				telemetry.MetricShadowResponseMismatchTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finality,
					"false",
					"false",
				).Inc()
				return
			}

			shadowSize, err := shadowResp.Size(shadowCtx)
			if err != nil {
				p.Logger.Error().Err(err).Msg("failed to compute size for shadow response")
				return
			}
			isShadowLarger := shadowSize > originalSize

			// Check if this shadow upstream has ignore fields configured for this method
			var ignoreFields []string
			if ups.Config().Shadow.IgnoreFields != nil {
				if fields, ok := ups.Config().Shadow.IgnoreFields[method]; ok {
					ignoreFields = fields
				}
			}

			// Calculate hashes, using ignored fields if configured
			var shadowHash string
			var expectedHash string
			var errHash error
			if len(ignoreFields) > 0 {
				// Recalculate both hashes with ignored fields for fair comparison
				expectedHash, err = resp.HashWithIgnoredFields(ignoreFields, ctx)
				if err != nil {
					p.Logger.Error().Err(err).Msg("failed to compute hash with ignored fields for original response")
				}
				shadowHash, errHash = shadowResp.HashWithIgnoredFields(ignoreFields, shadowCtx)
			} else {
				expectedHash, err = resp.Hash(ctx)
				if err != nil {
					p.Logger.Error().Err(err).Msg("failed to compute hash for original response")
				}
				shadowHash, errHash = shadowResp.Hash(shadowCtx)
			}

			if errHash != nil {
				telemetry.MetricShadowResponseErrorTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					"hash_error",
				).Inc()
				p.Logger.Debug().Err(errHash).
					Str("component", "shadowTraffic").
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Object("request", shadowReq).
					Object("response", shadowResp).
					Msg("failed to compute hash for shadow response")
				return
			}

			// Compare client-visible canonical hashes directly (no empty-shape masking
			// beyond the EVM range-query null -> [] compatibility rewrite applied to
			// both sides above): root-preserving CanonicalHash ensures null vs [] on
			// non-range methods and scalar zeros ("0x0" vs "0x") are always caught and
			// attributed with primaryPresence and shadowPresence.
			if shadowHash == expectedHash {
				telemetry.MetricShadowResponseIdenticalTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
				).Inc()
				p.Logger.Trace().
					Str("component", "shadowTraffic").
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Str("primaryPresence", primaryPresence).
					Str("shadowPresence", shadowPresenceLabel).
					Object("request", shadowReq).
					Object("response", shadowResp).
					Msg("shadow response identical to primary response")
			} else {
				telemetry.MetricShadowResponseMismatchTotal.WithLabelValues(
					p.Config.Id,
					ups.VendorName(),
					network.Label(),
					ups.Id(),
					method,
					finality,
					strconv.FormatBool(isShadowEmpty),
					strconv.FormatBool(isShadowLarger),
				).Inc()
				p.Logger.Error().
					Str("component", "shadowTraffic").
					Str("projectId", p.Config.Id).
					Str("networkId", network.Id()).
					Str("upstreamId", ups.Id()).
					Str("method", method).
					Str("primaryPresence", primaryPresence).
					Str("shadowPresence", shadowPresenceLabel).
					Str("expectedHash", expectedHash).
					Str("shadowHash", shadowHash).
					Strs("ignoredFields", ignoreFields).
					Object("request", shadowReq).
					Object("originalResponse", resp).
					Object("shadowResponse", shadowResp).
					Msg("shadow response hash mismatch")
			}
		}()
	}
}

// executionExceptionVerdict extracts the normalized JSON-RPC error code and
// normalized execution data from an ErrEndpointExecutionException so shadow
// comparison only treats two execution exceptions as identical when they agree
// on both client-visible verdict code (e.g. revert 3 vs insufficient funds
// -32003) and revert/execution payload data.
func executionExceptionVerdict(err error) (common.JsonRpcErrorNumber, string, bool) {
	if err == nil || !common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
		return 0, "", false
	}
	var jre *common.ErrJsonRpcExceptionInternal
	if !errors.As(err, &jre) || jre == nil {
		return 0, "", false
	}
	var rawData interface{}
	if jre.Details != nil {
		rawData = jre.Details["data"]
	}
	return jre.NormalizedCode(), normalizeExecErrorData(rawData), true
}

// normalizeExecErrorData normalizes optional JSON-RPC error data for shadow
// verdict comparison: absent data and empty "0x" both normalize to "", while
// non-empty hex payloads compare case-insensitively with exact byte width.
func normalizeExecErrorData(raw interface{}) string {
	if raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" || strings.EqualFold(s, "0x") {
			return ""
		}
		return strings.ToLower(s)
	}
	if b, err := common.SonicCfg.Marshal(raw); err == nil {
		return string(b)
	}
	return fmt.Sprint(raw)
}
