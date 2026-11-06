package erpc

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/auth"
	"github.com/erpc/erpc/clients"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/internal/policy/stdlib"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/grafana/sobek"
	"github.com/rs/zerolog"
)

// ScoreMetricsWindowSize is the FALLBACK rolling window the
// score-metrics tracker uses for per-upstream counters (errorRate,
// p95, throttle, lag, …) when a project's YAML doesn't set the
// canonical `scoreMetricsWindowSize` field. The tracker keeps a
// 10-bucket sliding window of this duration; one bucket rotates
// every windowSize/10, so the window is also the upper bound on how
// long a freshly-degraded upstream can keep its old healthy score
// before `excludeIf` / `sortByScore` see the new reality.
//
// 1 minute is the default — a balance of reaction speed and signal
// stability:
//   - reaction: a fully-broken upstream crosses `errorRate > 0.5`
//     within ~30s under steady traffic (50% of the window is enough
//     to flip the ratio); the next 1s eval tick excludes it. Block-lag
//     gates fire faster still (≤ statePollerInterval + 1s).
//   - stability: low-traffic networks with a handful of samples per
//     minute don't get whipsawed by a single bad request the way a
//     10-second window would (1 failure out of 5 calls = 20% spike).
//   - rotation cost: 10 buckets at 6s each = once-every-6s rotation
//     across all (upstream, method) tuples — sustainable at the
//     hundreds-of-upstreams × tens-of-methods scale typical of an
//     edge aggregator.
//
// Tune lower (30s, 15s) for high-RPS edges where reaction-time is
// paramount and per-window sample volume is high; tune higher (5m,
// 10m) for archival aggregators where signal stability matters more
// than detection speed.
var ScoreMetricsWindowSize = 1 * time.Minute

type ProjectsRegistry struct {
	logger *zerolog.Logger
	appCtx context.Context

	rateLimitersRegistry *upstream.RateLimitersRegistry
	sharedState          data.SharedStateRegistry
	evmJsonRpcCache      *evm.EvmJsonRpcCache
	svmJsonRpcCache      *svm.SvmJsonRpcCache
	preparedProjects     map[string]*PreparedProject
	staticProjects       []*common.ProjectConfig
	vendorsRegistry      *thirdparty.VendorsRegistry
	proxyPoolRegistry    *clients.ProxyPoolRegistry
	peerMesh             *mesh.Mesh
	meshCfg              *common.MeshConfig
	receiptHub           *evm.ReceiptMeshHub
	demandHub            *DemandMeshHub
	healthHub            *HealthMeshHub
	// userScript is the compiled program of the user's TS config file
	// (when LoadConfig went through the .ts path). nil for YAML. Passed
	// into every project's policy.Engine so its runtime pool can
	// evaluate the user's whole module in each runtime — keeping
	// closure variables + module-level helpers live in the same scope
	// as the `evalFunc` arrow functions the user wrote.
	userScript *sobek.Program
	// logClientIP is server.logClientIp, handed to every project (SetLogClientIP).
	logClientIP bool
}

func NewProjectsRegistry(
	appCtx context.Context,
	logger *zerolog.Logger,
	staticProjects []*common.ProjectConfig,
	sharedState data.SharedStateRegistry,
	evmJsonRpcCache *evm.EvmJsonRpcCache,
	svmJsonRpcCache *svm.SvmJsonRpcCache,
	rateLimitersRegistry *upstream.RateLimitersRegistry,
	vendorsRegistry *thirdparty.VendorsRegistry,
	proxyPoolRegistry *clients.ProxyPoolRegistry,
	userScript *sobek.Program,
) (*ProjectsRegistry, error) {
	reg := &ProjectsRegistry{
		appCtx:               appCtx,
		logger:               logger,
		staticProjects:       staticProjects,
		preparedProjects:     make(map[string]*PreparedProject),
		sharedState:          sharedState,
		rateLimitersRegistry: rateLimitersRegistry,
		evmJsonRpcCache:      evmJsonRpcCache,
		svmJsonRpcCache:      svmJsonRpcCache,
		vendorsRegistry:      vendorsRegistry,
		proxyPoolRegistry:    proxyPoolRegistry,
		userScript:           userScript,
	}

	for _, prjCfg := range staticProjects {
		_, err := reg.RegisterProject(prjCfg)
		if err != nil {
			return nil, err
		}
	}

	return reg, nil
}

// AttachPeerMesh binds the peer mesh and initializes shared mesh hubs across
// every prepared project and its networks registry.
func (r *ProjectsRegistry) AttachPeerMesh(m *mesh.Mesh, cfg *common.MeshConfig) {
	if r == nil || (m == nil && cfg == nil) {
		return
	}
	r.peerMesh = m
	r.meshCfg = cfg
	if m != nil && (cfg == nil || cfg.Pipelines == nil || cfg.Pipelines.ChainTracker.IsEnabled()) {
		scope := transport.ScopeRegion
		var ttl time.Duration
		if cfg != nil && cfg.Pipelines != nil && cfg.Pipelines.ChainTracker != nil {
			scope = transport.NormalizeScope(transport.Scope(cfg.Pipelines.ChainTracker.Scope))
			ttl = cfg.Pipelines.ChainTracker.ReceiptsTtl.Duration()
		}
		r.receiptHub = evm.NewReceiptMeshHub(m, scope, ttl)
		if cfg != nil && cfg.Pipelines != nil && cfg.Pipelines.ChainTracker.IsObserveOnly() {
			r.receiptHub.SetObserveOnly(true)
		}
	}
	if m != nil && (cfg == nil || cfg.Pipelines == nil || cfg.Pipelines.StatePollers.DemandHeartbeatsEnabled()) {
		r.demandHub = NewDemandMeshHub(r.appCtx, m)
	}
	if m != nil && (cfg == nil || cfg.Pipelines == nil || cfg.Pipelines.HealthHints.IsEnabled()) {
		var hcfg *common.MeshHealthHintsPipelineConfig
		if cfg != nil && cfg.Pipelines != nil {
			hcfg = cfg.Pipelines.HealthHints
		}
		r.healthHub = NewHealthMeshHub(r.appCtx, m, hcfg)
	}
	for _, pp := range r.preparedProjects {
		if pp != nil {
			if r.healthHub != nil {
				r.healthHub.RegisterProject(pp)
			}
			if pp.networksRegistry != nil {
				pp.networksRegistry.AttachPeerMesh(m, cfg, r.receiptHub, r.demandHub, r.healthHub)
			}
		}
	}
}

// SetLogClientIP turns the caller's IP in the proxy logs on or off for every
// project, registered or yet to be (server.logClientIp). Call it before serving.
func (r *ProjectsRegistry) SetLogClientIP(on bool) {
	r.logClientIP = on
	for _, p := range r.preparedProjects {
		p.logClientIP = on
	}
}

func (r *ProjectsRegistry) Bootstrap(appCtx context.Context) {
	for _, prj := range r.preparedProjects {
		prj.Bootstrap(appCtx)
	}
}

func (r *ProjectsRegistry) GetProject(projectId string) (project *PreparedProject, err error) {
	if projectId == "" {
		return nil, nil
	}
	project, exists := r.preparedProjects[projectId]
	if !exists {
		return nil, common.NewErrProjectNotFound(projectId)
	}
	return project, nil
}

func (r *ProjectsRegistry) RegisterProject(prjCfg *common.ProjectConfig) (*PreparedProject, error) {
	if _, ok := r.preparedProjects[prjCfg.Id]; ok {
		return nil, common.NewErrProjectAlreadyExists(prjCfg.Id)
	}

	lg := r.logger.With().Str("projectId", prjCfg.Id).Logger()

	// Score-metrics window: prefer the project's explicit YAML value;
	// fall back to the package-level default (10m in production, 30s
	// for the erpc-simulator which sets it in init()).
	metricsWindow := ScoreMetricsWindowSize
	if d := prjCfg.ScoreMetricsWindowSize.Duration(); d > 0 {
		metricsWindow = d
	}
	metricsTracker := health.NewTracker(&lg, prjCfg.Id, metricsWindow)
	// Start the rotation goroutine that advances the rolling window
	// every `metricsWindow / rollingBuckets`. Without this the
	// per-upstream counters + quantile sketch accumulate forever,
	// which silently turns the rolling window into a "since process
	// start" window — degradations get diluted by lifetime traffic
	// and the score chip barely budges no matter how the upstream
	// behaves now.
	metricsTracker.Bootstrap(r.appCtx)
	providersRegistry, err := thirdparty.NewProvidersRegistry(
		&lg,
		r.vendorsRegistry,
		prjCfg.Providers,
		prjCfg.UpstreamDefaults,
	)
	if err != nil {
		return nil, err
	}
	pp := &PreparedProject{
		Config:               prjCfg,
		Logger:               &lg,
		rateLimitersRegistry: r.rateLimitersRegistry,
		cfgMu:                sync.RWMutex{},
	}
	upstreamsRegistry := upstream.NewUpstreamsRegistry(
		r.appCtx,
		&lg,
		prjCfg.Id,
		prjCfg.Upstreams,
		r.sharedState,
		r.rateLimitersRegistry,
		r.vendorsRegistry,
		providersRegistry,
		r.proxyPoolRegistry,
		metricsTracker,
		func(ups *upstream.Upstream) error {
			ntwId := ups.NetworkId()
			if ntwId == "" {
				return fmt.Errorf("upstream %s has no network id set yet", ups.Id())
			}
			ntw, err := pp.networksRegistry.GetNetwork(r.appCtx, ntwId)
			if err != nil {
				return err
			}
			ups.SetNetworkConfig(ntw.cfg)
			// Routing and head votes read the policy's eligible set: it takes
			// the upstream in before its source opens, so no head of it is
			// held back from the vote.
			pp.policyEngine.UpstreamsChanged(ntwId)
			// A new upstream may be a source: the reconciler picks it up now.
			ntw.sources.wake()
			return nil
		},
	)

	upstreamsRegistry.SetNetworkConfigResolver(func(upsCfg *common.UpstreamConfig) *common.NetworkConfig {
		var wantId string
		if upsCfg != nil {
			if upsCfg.Evm != nil && upsCfg.Evm.ChainId > 0 {
				wantId = util.EvmNetworkId(upsCfg.Evm.ChainId)
			} else if upsCfg.Svm != nil && upsCfg.Svm.Cluster != "" {
				wantId = util.SvmNetworkId(upsCfg.Svm.Chain, upsCfg.Svm.Cluster)
			}
			if wantId != "" {
				if nc := pp.FindNetworkConfig(wantId); nc != nil {
					return nc
				}
			}
		}
		if prjCfg.NetworkDefaults != nil && prjCfg.NetworkDefaults.MaxResponseBytes != nil {
			return &common.NetworkConfig{MaxResponseBytes: prjCfg.NetworkDefaults.MaxResponseBytes}
		}
		// Only apply the largest per-network cap fallback when the upstream's
		// network ID is genuinely unknown yet (auto-detection); a known lazy
		// network with no networkDefaults cap must remain uncapped.
		if wantId != "" {
			return nil
		}
		pp.cfgMu.RLock()
		var maxCap int64
		for _, nc := range pp.Config.Networks {
			if nc != nil {
				if c := nc.MaxResponseBytesLimit(); c > maxCap {
					maxCap = c
				}
			}
		}
		pp.cfgMu.RUnlock()
		if maxCap > 0 {
			c := maxCap
			return &common.NetworkConfig{MaxResponseBytes: &c}
		}
		return nil
	})

	if prjCfg.Auth != nil {
		consumerAuthRegistry, err := auth.NewAuthRegistry(r.appCtx, &lg, prjCfg.Id, prjCfg.Auth, r.rateLimitersRegistry)
		if err != nil {
			return nil, err
		}
		pp.consumerAuthRegistry = consumerAuthRegistry
	}

	pp.upstreamsRegistry = upstreamsRegistry
	pp.policyEngine = policy.NewEngine(
		r.appCtx,
		&lg,
		prjCfg.Id,
		metricsTracker,
		stdlib.Install,
		r.userScript,
	)
	pp.networksRegistry = NewNetworksRegistry(
		pp,
		r.appCtx,
		upstreamsRegistry,
		metricsTracker,
		r.evmJsonRpcCache,
		r.svmJsonRpcCache,
		r.rateLimitersRegistry,
		pp.policyEngine,
		&lg,
	)
	if prjCfg.AllowClientDirectives != nil {
		matcher, err := compileClientDirectiveMatcher(*prjCfg.AllowClientDirectives)
		if err != nil {
			return nil, fmt.Errorf("failed to parse AllowClientDirectives: %w", err)
		}
		pp.allowClientDirectiveMatcher = matcher
	}
	if prjCfg.Auth != nil {
		for _, strategy := range prjCfg.Auth.Strategies {
			if strategy == nil || strategy.AllowClientDirectives == nil {
				continue
			}
			pattern := *strategy.AllowClientDirectives
			if _, done := pp.strategyDirectiveMatchers[pattern]; done {
				continue
			}
			matcher, err := compileClientDirectiveMatcher(pattern)
			if err != nil {
				return nil, fmt.Errorf("failed to parse auth strategy AllowClientDirectives: %w", err)
			}
			if pp.strategyDirectiveMatchers == nil {
				pp.strategyDirectiveMatchers = make(map[string]common.MatcherFunc, len(prjCfg.Auth.Strategies))
			}
			pp.strategyDirectiveMatchers[pattern] = matcher
		}
	}
	pp.logClientIP = r.logClientIP
	r.preparedProjects[prjCfg.Id] = pp

	r.logger.Info().Msgf("registered project %s", prjCfg.Id)

	return pp, nil
}

// compileClientDirectiveMatcher turns an `allowClientDirectives` pattern into a
// matcher. An empty pattern denies every directive; any other pattern is a
// wildcard match over directive names. Shared by the project-level default and
// the per-auth-strategy override so both spell "" the same way.
func compileClientDirectiveMatcher(pattern string) (common.MatcherFunc, error) {
	if pattern == "" {
		return common.DenyAllClientDirectives, nil
	}
	return common.NewWildcardMatcher(pattern)
}

func (r *ProjectsRegistry) GetAll() []*PreparedProject {
	projects := make([]*PreparedProject, 0, len(r.preparedProjects))
	for _, project := range r.preparedProjects {
		projects = append(projects, project)
	}
	return projects
}
