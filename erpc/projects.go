package erpc

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/auth"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"
)

// maxIntegrityTraceResponseBytes caps the served-response body recorded on the
// Project.Forward span for a saved (integrity-caught) request in detailed tracing.
const maxIntegrityTraceResponseBytes = 128 * 1024

type PreparedProject struct {
	Config                      *common.ProjectConfig
	Logger                      *zerolog.Logger
	networksRegistry            *NetworksRegistry
	consumerAuthRegistry        *auth.AuthRegistry
	rateLimitersRegistry        *upstream.RateLimitersRegistry
	upstreamsRegistry           *upstream.UpstreamsRegistry
	policyEngine                *policy.Engine
	allowClientDirectiveMatcher common.MatcherFunc
	// strategyDirectiveMatchers holds the compiled matcher for every distinct
	// `allowClientDirectives` pattern configured on an auth strategy, keyed by
	// the raw pattern. Built once at registration and read-only afterwards, so
	// resolving a caller's matcher is a map lookup rather than a regex compile.
	strategyDirectiveMatchers map[string]common.MatcherFunc
	// logClientIP mirrors server.logClientIp: add the caller's IP to the proxy logs.
	logClientIP bool
	cfgMu       sync.RWMutex
}

type ProjectHealthInfo struct {
	upstream.UpstreamsHealth
	Initialization *util.InitializerStatus `json:"initialization,omitempty"`
}

// clientDirectiveMatcherFor returns the client-directive matcher that governs
// this caller: the capability granted by the auth strategy that authenticated
// them when present, otherwise the project-level default.
//
// Because the override travels on the User populated by an auth strategy, a
// caller identified only via `trustUserIdHeader` always falls through to the
// project default — an unvalidated header cannot widen directive access.
func (p *PreparedProject) clientDirectiveMatcherFor(user *common.User) common.MatcherFunc {
	if user == nil || user.AllowClientDirectives == nil {
		return p.allowClientDirectiveMatcher
	}
	if m, ok := p.strategyDirectiveMatchers[*user.AllowClientDirectives]; ok {
		return m
	}
	return p.allowClientDirectiveMatcher
}

func (p *PreparedProject) Bootstrap(appCtx context.Context) {
	p.upstreamsRegistry.Bootstrap(appCtx)
	p.networksRegistry.Bootstrap(appCtx)
}

func (p *PreparedProject) GetNetwork(ctx context.Context, networkId string) (*Network, error) {
	return p.networksRegistry.GetNetwork(ctx, networkId)
}

// FindNetworkConfig returns the existing config for the given network, or nil.
// Safe for concurrent use.
func (p *PreparedProject) FindNetworkConfig(networkId string) *common.NetworkConfig {
	p.cfgMu.RLock()
	defer p.cfgMu.RUnlock()
	for _, cfg := range p.Config.Networks {
		if cfg.NetworkId() == networkId {
			return cfg
		}
	}
	return nil
}

// ExposeNetworkConfig is used to add lazy-loaded network configs to the project
// so that other components can use them, also is returned via erpc_project admin API.
func (p *PreparedProject) ExposeNetworkConfig(nwCfg *common.NetworkConfig) {
	p.cfgMu.Lock()
	defer p.cfgMu.Unlock()

	if p.Config.Networks == nil {
		p.Config.Networks = []*common.NetworkConfig{}
	}
	var existing *common.NetworkConfig
	for _, nw := range p.Config.Networks {
		if nw.NetworkId() == nwCfg.NetworkId() {
			existing = nw
			break
		}
	}
	if existing == nil {
		p.Config.Networks = append(p.Config.Networks, nwCfg)
	}
}

func (p *PreparedProject) GetNetworks() []*Network {
	return p.networksRegistry.GetNetworks()
}

func (p *PreparedProject) GatherHealthInfo() (*ProjectHealthInfo, error) {
	upstreamsHealth, err := p.upstreamsRegistry.GetUpstreamsHealth()
	if err != nil {
		return nil, err
	}
	return &ProjectHealthInfo{
		UpstreamsHealth: *upstreamsHealth,
		Initialization:  p.networksRegistry.initializer.Status(),
	}, nil
}

func (p *PreparedProject) AuthenticateConsumer(ctx context.Context, req *common.NormalizedRequest, method string, ap *auth.AuthPayload) (*common.User, error) {
	if p.consumerAuthRegistry != nil {
		return p.consumerAuthRegistry.Authenticate(ctx, req, method, ap)
	}
	return nil, nil
}

// AcceptsConsumerPayload reports whether any consumer auth strategy accepts
// ap for some method (see auth.AuthRegistry.AcceptsPayload).
func (p *PreparedProject) AcceptsConsumerPayload(ctx context.Context, req *common.NormalizedRequest, ap *auth.AuthPayload) error {
	if p.consumerAuthRegistry != nil {
		return p.consumerAuthRegistry.AcceptsPayload(ctx, req, ap)
	}
	return nil
}

// networkLabelIfKnown resolves the metric label for an already-configured or
// prepared network without triggering lazy network bootstrap. Unconfigured
// network IDs collapse to "<unknown>" to bound network label cardinality.
func (p *PreparedProject) networkLabelIfKnown(networkId string) string {
	if nw := p.networksRegistry.GetPreparedNetwork(networkId); nw != nil {
		return nw.Label()
	}
	if canonicalId, ok := util.CanonicalNetworkId(networkId); ok {
		if cfg := p.FindNetworkConfig(canonicalId); cfg != nil {
			if cfg.Alias != "" {
				return cfg.Alias
			}
			return canonicalId
		}
	}
	return "<unknown>"
}

// CheckMethodAllowed enforces project-level ignoreMethods / allowMethods after
// authentication and network ID parsing, but before lazy network bootstrap so
// denied requests never trigger upstream probing or poller startup. Denied
// calls are attributed to user, known network, and agent_name on the standard
// network request counters without consuming project rate-limit permits or
// skewing request duration histograms.
func (p *PreparedProject) CheckMethodAllowed(networkId string, nq *common.NormalizedRequest, method string, headers http.Header, queryArgs map[string][]string) error {
	allowed, err := isMethodAllowed(p, method)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	deniedErr := common.NewErrProjectMethodIgnored(p.Config.Id, method)
	if nq != nil {
		uaMode := common.UserAgentTrackingModeSimplified
		if p.Config != nil && p.Config.UserAgentMode != "" {
			uaMode = p.Config.UserAgentMode
		}
		nq.EnrichFromHttp(headers, queryArgs, uaMode)
		networkLabel := p.networkLabelIfKnown(networkId)
		finality := common.DataFinalityStateUnknown.String()
		// Keep raw method attribution for identified callers (auth strategy or
		// trusted header), but collapse anonymous denials on no-auth projects to
		// "<ignored>" so unauthenticated random methods cannot explode Prometheus
		// series cardinality in either compact or verbose errorLabelMode.
		category := method
		metricErr := deniedErr
		if nq.User() == nil {
			category = "<ignored>"
			metricErr = common.NewErrProjectMethodIgnored(p.Config.Id, "<ignored>")
		}
		telemetry.CounterHandle(telemetry.MetricNetworkRequestsReceived,
			p.Config.Id, networkLabel, category, finality, nq.UserId(), nq.AgentName(),
		).Inc()
		telemetry.CounterHandle(telemetry.MetricNetworkFailedRequests,
			p.Config.Id,
			networkLabel,
			category,
			"0",
			common.ErrorFingerprint(metricErr),
			string(common.ClassifySeverity(deniedErr)),
			finality,
			nq.UserId(),
			nq.AgentName(),
		).Inc()
	}
	return deniedErr
}

func (p *PreparedProject) Forward(ctx context.Context, networkId string, nq *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	start := time.Now()
	ctx, span := common.StartDetailSpan(ctx, "Project.Forward")
	defer span.End()

	network, err := p.networksRegistry.GetNetwork(ctx, networkId)
	if err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}
	// Ensure project label is available for budget decision metrics by setting network on request early
	nq.SetNetwork(network)
	network.ClientRequested()
	if err := p.AcquireRateLimitPermit(ctx, nq); err != nil {
		common.SetTraceSpanError(span, err)
		if m, _ := nq.Method(); canonicalQueryMethod(m) != "" {
			return nil, queryJsonRpcError(err)
		}
		return nil, err
	}
	// The safe-block source picks the request's lane, so it routes before
	// the first Head read (finality, the pre-forward hooks): a request takes
	// its lane's Head once (spec §7).
	if err := evm.ApplySafeBlockSource(ctx, network, nq); err != nil {
		common.SetTraceSpanError(span, err)
		return nil, err
	}

	method, _ := nq.Method()

	// Get initial finality from request
	reqFinality := nq.Finality(ctx)

	telemetry.CounterHandle(telemetry.MetricNetworkRequestsReceived,
		p.Config.Id, network.Label(), method, reqFinality.String(), nq.UserId(), nq.AgentName(),
	).Inc()
	lgc := p.Logger.With().
		Str("component", "proxy").
		Str("projectId", p.Config.Id).
		Str("networkId", network.Id()).
		Str("method", method).
		Interface("id", nq.ID()).
		Str("ptr", fmt.Sprintf("%p", nq))
	if p.logClientIP {
		lgc = lgc.Str("clientIP", nq.ClientIP())
	}
	lg := lgc.Logger()

	resp, err := p.doForward(ctx, network, nq)

	// Per-request integrity latency overhead (data-checks + aux force-fetches the
	// request waited on, summed across attempts). Recorded for both success and
	// failure outcomes; excludes failover latency from rejections.
	if oh := nq.IntegrityOverhead(); oh > 0 {
		telemetry.ObserverHandle(telemetry.MetricIntegrityOverhead, p.Config.Id, network.Label(), method).Observe(oh.Seconds())
	}

	if err != nil {
		common.SetTraceSpanError(span, err)
	}

	// Get finality from response if available, otherwise use request finality
	finality := reqFinality
	if resp != nil {
		finality = resp.Finality(ctx)
	}

	if err == nil && resp != nil {
		p.dispatchShadow(ctx, &lg, network, method, nq, resp, nil, finality)
		// Saved: an integrity check rejected a bad response earlier in this request
		// and the failover ultimately returned a good one — without the module the
		// client would have gotten the wrong/invalid response.
		if nq.IntegrityCaught() {
			telemetry.MetricIntegritySaved.WithLabelValues(p.Config.Id, network.Label(), method, nq.IntegrityRejectedFinality()).Inc()
			// Record the corrected (served) body once, so a by-hand sanity check can
			// compare it against the rejected "original" body on the integrity span.
			// Reliable here (IntegrityCaught is set, the outcome is known) unlike the
			// racy hedged pass. The IsTracingDetailed gate short-circuits before any
			// body copy, so it's zero-cost when tracing is off.
			if common.IsTracingDetailed() {
				if jrr, jerr := resp.JsonRpcResponse(ctx); jerr == nil && jrr != nil {
					body := jrr.GetResultBytes()
					if len(body) > maxIntegrityTraceResponseBytes {
						body = body[:maxIntegrityTraceResponseBytes]
					}
					span.SetAttributes(attribute.String("integrity.served_response", string(body)))
				}
			}
		}
		vendor, upstreamId := resp.SourceLabels()

		if network.cfg.Architecture == common.ArchitectureEvm {
			if _, bn, e := evm.ExtractBlockReferenceFromResponse(ctx, resp); e == nil && bn > 0 {
				// Record block-range heatmap using dynamic buckets and human-readable labels
				recordEvmBlockRangeHeatmap(ctx, p.Config.Id, network, method, nq, resp)
			}
		}
		telemetry.CounterHandle(telemetry.MetricNetworkSuccessfulRequests,
			p.Config.Id,
			network.Label(),
			vendor,
			upstreamId,
			method,
			strconv.FormatInt(int64(resp.Attempts()), 10),
			finality.String(),
			strconv.FormatBool(resp.ResultPresence(ctx) != common.ResultPresent),
			nq.UserId(),
			nq.AgentName(),
		).Inc()
		dur := time.Since(start)
		resp.SetDuration(dur)
		if lg.GetLevel() == zerolog.TraceLevel {
			lg.Info().Dur("durationMs", dur).Object("response", resp).Msgf("successfully forwarded request for network")
		} else {
			lg.Info().Dur("durationMs", dur).Msgf("successfully forwarded request for network")
		}
		telemetry.ObserverHandle(telemetry.MetricNetworkRequestDuration,
			p.Config.Id,
			network.Label(),
			vendor,
			upstreamId,
			method,
			finality.String(),
			nq.UserId(),
		).Observe(dur.Seconds())
		// Only an answer an upstream sent now has a try to time; a cache hit
		// or a multiplexed copy, which caused no try, is left out.
		if try, ok := resp.TryDuration(); ok {
			telemetry.ObserverHandle(telemetry.MetricNetworkAnswerDuration,
				p.Config.Id,
				network.Label(),
				vendor,
				upstreamId,
				method,
				finality.String(),
				nq.UserId(),
			).Observe(try.Seconds())
		}
		return resp, err
	} else {
		// FALLBACK SERVE: a fallback-eligible rejection (recordOnly verdict
		// escalated by autoCorrectWhenPossible) hunted a validated replacement
		// and found none. The policy's promise is that the client never pays
		// an error for such a mismatch — serve the flagged original, recorded
		// loudly. Deliberately checked before any error classification: ANY
		// terminal failure while a stash exists is strictly worse for the
		// client than the stashed answer the policy already deemed serveable.
		if fb := nq.TakeIntegrityFallbackResponse(); fb != nil && fb.Response != nil {
			fbFinality := reqFinality
			if f := fb.Response.Finality(ctx); f != common.DataFinalityStateUnknown {
				fbFinality = f
			}
			p.dispatchShadow(ctx, &lg, network, method, nq, fb.Response, nil, fbFinality)
			telemetry.MetricIntegrityFallbackServed.WithLabelValues(
				p.Config.Id, network.Label(), method, fb.CheckID, fb.Finality,
			).Inc()
			lg.Warn().
				Str("check", fb.CheckID).
				Str("finality", fb.Finality).
				Str("reason", fb.Reason).
				Err(err).
				Msg("integrity: no validated replacement found — serving the flagged original (recordOnly policy)")
			fb.Response.SetDuration(time.Since(start))
			return fb.Response, nil
		}
		p.dispatchShadow(ctx, &lg, network, method, nq, nil, err, finality)
		// Failed due to integrity: a check rejected a response and no good one was
		// found (every candidate failed), so the request errored rather than serving
		// bad data. The rejecting check is the "why".
		if nq.IntegrityCaught() {
			rejectedCheck := nq.IntegrityRejectedCheck()
			telemetry.MetricIntegrityFailed.WithLabelValues(p.Config.Id, network.Label(), method, rejectedCheck, nq.IntegrityRejectedFinality()).Inc()
			// This rejection corrected nothing — no upstream produced an acceptable
			// response. Repeated on the same (network, check) that is the all-upstream
			// signature of a check which is protocol-invalid for the chain rather than
			// catching corruption, and it converts straight into client errors because
			// it defeats failover. Report it so the chain profile is reviewed in
			// minutes rather than hours. The verdict is deliberately NOT changed here:
			// when every vendor really is wrong, erroring beats serving known-bad data.
			if report, count := integrity.RecordExhaustion(network.Label(), rejectedCheck); report {
				telemetry.MetricIntegrityProtocolSuspect.WithLabelValues(p.Config.Id, network.Label(), rejectedCheck).Inc()
				lg.Warn().
					Str("check", rejectedCheck).
					Str("networkLabel", network.Label()).
					Int("exhaustionsInWindow", count).
					Dur("window", integrity.ExhaustionWindow()).
					Msg("integrity: check is failing across all upstreams (protocol-invalid signature) — review the chain profile for this network")
			}
		}
		if common.IsClientError(err) || common.HasErrorCode(err, common.ErrCodeEndpointExecutionException) {
			lg.Info().Err(err).Msgf("finished forwarding request for network with some client-side exception")
		} else {
			if lg.GetLevel() <= zerolog.DebugLevel {
				lg.Info().Err(err).Object("request", nq).Msgf("failed to forward request for network")
			} else {
				lg.Info().Err(err).Msgf("failed to forward request for network")
			}
		}
		telemetry.CounterHandle(telemetry.MetricNetworkFailedRequests,
			network.projectId,
			network.Label(),
			method,
			strconv.FormatInt(int64(resp.Attempts()), 10),
			common.ErrorFingerprint(err),
			string(common.ClassifySeverity(err)),
			finality.String(),
			nq.UserId(),
			nq.AgentName(),
		).Inc()
		telemetry.ObserverHandle(telemetry.MetricNetworkRequestDuration,
			p.Config.Id,
			network.Label(),
			"<error>",
			"<error>",
			method,
			finality.String(),
			nq.UserId(),
		).Observe(time.Since(start).Seconds())
	}

	return nil, err
}

// dispatchShadow mirrors the final client-visible outcome (after integrity
// fallback selection) to any sampled shadow upstreams. Cloning runs
// synchronously so callers may safely release resp after Forward returns.
func (p *PreparedProject) dispatchShadow(
	ctx context.Context,
	lg *zerolog.Logger,
	network *Network,
	method string,
	nq *common.NormalizedRequest,
	resp *common.NormalizedResponse,
	err error,
	finality common.DataFinalityState,
) {
	// Skip eRPC-managed virtual filter methods because shadows would create
	// unrelated filter IDs and cannot be meaningfully compared on polls or uninstalls.
	if network.isVirtualFilterMethod(method) {
		return
	}
	shadows := p.shadowTargets(network, nq, method, network.ShadowUpstreams())
	if len(shadows) == 0 {
		return
	}
	if resp != nil {
		jrr, jerr := resp.JsonRpcResponse(ctx)
		if jerr != nil || jrr == nil {
			if jerr != nil {
				lg.Error().Err(jerr).Msgf("failed to parse response for shadow requests")
			} else {
				lg.Error().Msgf("failed to parse response for shadow requests: nil jsonRpcResponse")
			}
			return
		}
		if common.IsTxBroadcastMethod(method) && jrr.Error != nil {
			return
		}
		jrc, cerr := jrr.Clone()
		if cerr != nil {
			lg.Error().Err(cerr).Msgf("failed to clone json-rpc response for shadow requests")
			return
		}
		cloneResp := common.NewNormalizedResponse().WithRequest(nq).WithJsonRpcResponse(jrc)
		cloneResp.WithSourceOf(resp)
		cloneResp.SetAttempts(resp.Attempts())
		cloneResp.SetRetries(resp.Retries())
		cloneResp.SetHedges(resp.Hedges())
		cloneResp.SetEvmBlockRef(resp.EvmBlockRef())
		cloneResp.SetEvmBlockNumber(resp.EvmBlockNumber())
		go p.executeShadowRequests(ctx, network, shadows, nq, cloneResp, nil, finality)
		return
	}
	if common.IsTxBroadcastMethod(method) {
		return
	}
	if shouldMirrorPrimaryError(nq, err) {
		go p.executeShadowRequests(ctx, network, shadows, nq, nil, err, finality)
	}
}

func (p *PreparedProject) doForward(ctx context.Context, network *Network, nq *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	resp, err := p.forwardWithHooks(ctx, network, nq)
	// Post-forward hooks, short-circuits and cache hits build responses from
	// the typed request id, so the client's id is stamped last, here.
	if serr := stampClientResponseID(ctx, nq, resp); serr != nil && err == nil {
		err = serr
	}
	return resp, err
}

func (p *PreparedProject) forwardWithHooks(ctx context.Context, network *Network, nq *common.NormalizedRequest) (*common.NormalizedResponse, error) {
	h := network.architectureHandler
	if h != nil {
		// Early, project-level pre-forward (cache-affecting, upstream-agnostic)
		if handled, resp, err := h.HandleProjectPreForward(ctx, network, nq); handled {
			return h.HandleNetworkPostForward(ctx, network, nq, resp, err)
		}
	}

	// If not handled, then fallback to the normal forward
	resp, err := network.Forward(ctx, nq)
	if h != nil {
		return h.HandleNetworkPostForward(ctx, network, nq, resp, err)
	}
	return resp, err
}

func (p *PreparedProject) AcquireRateLimitPermit(ctx context.Context, req *common.NormalizedRequest) error {
	if p.Config.RateLimitBudget == "" {
		return nil
	}

	rlb, errNetLimit := p.rateLimitersRegistry.GetBudget(p.Config.RateLimitBudget)
	if errNetLimit != nil {
		return errNetLimit
	}
	if rlb == nil {
		return nil
	}

	method, errMethod := req.Method()
	if errMethod != nil {
		return errMethod
	}
	lg := p.Logger.With().Str("method", method).Logger()

	rules, errRules := rlb.GetRulesByMethod(method)
	if errRules != nil {
		return errRules
	}
	lg.Debug().Msgf("found %d network-level rate limiters", len(rules))

	if len(rules) > 0 {
		allowed, err := rlb.TryAcquirePermit(ctx, p.Config.Id, req, method, "", "", "", "project")
		if err != nil {
			return err
		}
		if !allowed {
			return common.NewErrProjectRateLimitRuleExceeded(
				p.Config.Id,
				p.Config.RateLimitBudget,
				fmt.Sprintf("method:%s", method),
			)
		}
	}

	return nil
}

// shouldMirrorPrimaryError reports whether a failed primary request should be
// mirrored to shadow upstreams for error -> present/empty_set transition
// tracking. Pre-dispatch denials (client errors, auth, network/project/auth
// rate-limit budgets, uninitialized/unsupported networks, block-availability
// skips, local upstream rate-limit denials, and open circuit breakers) never
// dial an upstream transport and must never trigger billable shadow calls.
func shouldMirrorPrimaryError(nq *common.NormalizedRequest, err error) bool {
	if err == nil || nq == nil || common.IsClientError(err) {
		return false
	}
	if common.HasErrorCode(
		err,
		common.ErrCodeNetworkRateLimitRuleExceeded,
		common.ErrCodeProjectRateLimitRuleExceeded,
		common.ErrCodeAuthRateLimitRuleExceeded,
		common.ErrCodeAuthUnauthorized,
		common.ErrCodeNetworkInitializing,
		common.ErrCodeNetworkNotSupported,
		common.ErrCodeNetworkNotFound,
		common.ErrCodeProjectNotFound,
		common.ErrCodeNetworkNoUpstreamsAvailable,
	) {
		return false
	}
	st := nq.ExecState()
	if st == nil {
		return false
	}
	for _, attempt := range st.UpstreamAttemptLog() {
		switch attempt.Outcome {
		case common.UpstreamOutcomeSkipped, common.UpstreamOutcomeBreakerOpen:
			continue
		default:
			return true
		}
	}
	return false
}
