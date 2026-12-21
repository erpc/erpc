package erpc

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/consensus"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/indexer"
	"github.com/erpc/erpc/indexer/mempool"
	"github.com/erpc/erpc/internal/policy"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
)

type NetworksRegistry struct {
	project              *PreparedProject
	appCtx               context.Context
	upstreamsRegistry    *upstream.UpstreamsRegistry
	metricsTracker       *health.Tracker
	evmJsonRpcCache      *evm.EvmJsonRpcCache
	svmJsonRpcCache      *svm.SvmJsonRpcCache
	rateLimitersRegistry *upstream.RateLimitersRegistry
	policyEngine         *policy.Engine
	peerMesh             *mesh.Mesh
	meshCfg              *common.MeshConfig
	receiptHub           *evm.ReceiptMeshHub
	demandHub            *DemandMeshHub
	healthHub            *HealthMeshHub
	preparedNetworks     sync.Map // map[string]*Network
	aliasToNetworkId     map[string]aliasEntry
	aliasMu              *sync.RWMutex
	initializer          *util.Initializer
	logger               *zerolog.Logger
	// bg runs the background bootstrap of the configured networks.
	bg util.Goroutines
}

// wait waits, once the app ctx ended, until no goroutine of the registry,
// its network bootstraps or its networks runs (Network.wait).
func (nr *NetworksRegistry) wait() {
	nr.bg.Wait()
	nr.initializer.Wait()
	for _, n := range nr.GetNetworks() {
		n.wait()
	}
}

type aliasEntry struct {
	architecture string
	chainID      string
}

func NewNetworksRegistry(
	project *PreparedProject,
	appCtx context.Context,
	upstreamsRegistry *upstream.UpstreamsRegistry,
	metricsTracker *health.Tracker,
	evmJsonRpcCache *evm.EvmJsonRpcCache,
	svmJsonRpcCache *svm.SvmJsonRpcCache,
	rateLimitersRegistry *upstream.RateLimitersRegistry,
	policyEngine *policy.Engine,
	logger *zerolog.Logger,
) *NetworksRegistry {
	lg := logger.With().Str("component", "networksRegistry").Logger()
	r := &NetworksRegistry{
		project:              project,
		appCtx:               appCtx,
		upstreamsRegistry:    upstreamsRegistry,
		metricsTracker:       metricsTracker,
		evmJsonRpcCache:      evmJsonRpcCache,
		svmJsonRpcCache:      svmJsonRpcCache,
		rateLimitersRegistry: rateLimitersRegistry,
		policyEngine:         policyEngine,
		preparedNetworks:     sync.Map{},
		aliasToNetworkId:     map[string]aliasEntry{},
		aliasMu:              &sync.RWMutex{},
		initializer: util.NewInitializer(appCtx, &lg, &util.InitializerConfig{
			TaskTimeout:   120 * time.Second,
			AutoRetry:     true,
			RetryFactor:   1.5,
			RetryMinDelay: 3 * time.Second,
			RetryMaxDelay: 15 * time.Minute,
		}),
		logger: logger,
	}
	// Eagerly register aliases from statically defined networks so aliasing works immediately
	if project != nil && project.Config != nil {
		project.cfgMu.RLock()
		for _, nwCfg := range project.Config.Networks {
			if nwCfg != nil && nwCfg.Alias != "" {
				// SplitN limit 2: three-part SVM IDs (svm:<chain>:<cluster>) keep
				// the chain:cluster tail as the chainID half of the alias entry.
				parts := strings.SplitN(nwCfg.NetworkId(), ":", 2)
				if len(parts) == 2 {
					r.registerAlias(nwCfg.Alias, parts[0], parts[1])
				}
			}
		}
		project.cfgMu.RUnlock()
	}
	return r
}

// AttachPeerMesh binds the peer mesh and hubs onto all existing and
// future networks in this registry.
func (nr *NetworksRegistry) AttachPeerMesh(m *mesh.Mesh, cfg *common.MeshConfig, receiptHub *evm.ReceiptMeshHub, demandHub *DemandMeshHub, healthHub *HealthMeshHub) {
	if nr == nil {
		return
	}
	nr.peerMesh = m
	nr.meshCfg = cfg
	nr.receiptHub = receiptHub
	nr.demandHub = demandHub
	nr.healthHub = healthHub
	for _, n := range nr.GetNetworks() {
		n.AttachPeerMesh(m, cfg, receiptHub, demandHub, healthHub)
	}
}

func NewNetwork(
	appCtx context.Context,
	logger *zerolog.Logger,
	projectId string,
	nwCfg *common.NetworkConfig,
	rateLimitersRegistry *upstream.RateLimitersRegistry,
	upstreamsRegistry *upstream.UpstreamsRegistry,
	metricsTracker *health.Tracker,
	policyEngine *policy.Engine,
) (*Network, error) {
	lg := logger.With().Str("component", "proxy").Str("networkId", nwCfg.NetworkId()).Logger()

	// projectId is threaded into consensus so project-keyed recovery (admin
	// uncordon sit-out reset) can scope same-ID upstreams per project.
	// The per-network executor itself keeps using the metrics-tracker label.

	// Build a provider that resolves the dynamic block-unavailable retry delay
	// from the network's EMA-estimated block time. Returns 0 before warmup so
	// the static fallback kicks in.
	var dynamicBlockUnavailableDelay func() time.Duration
	if metricsTracker != nil {
		networkId := nwCfg.NetworkId()
		mult := common.DefaultBlockUnavailableDelayMultiplier
		if nwCfg.Evm != nil && nwCfg.Evm.BlockUnavailableDelayMultiplier != nil && *nwCfg.Evm.BlockUnavailableDelayMultiplier > 0 {
			mult = *nwCfg.Evm.BlockUnavailableDelayMultiplier
		}
		dynamicBlockUnavailableDelay = func() time.Duration {
			if bt := metricsTracker.GetNetworkBlockTime(networkId); bt > 0 {
				return time.Duration(float64(bt) * mult)
			}
			return 0
		}
	}

	// Build one networkExecutor per Failsafe config entry, plus a no-op
	// catch-all so unmatched (method, finality) pairs always resolve.
	// The executors read the cache through the Network: cacheDal is set
	// after NewNetwork returns (prepareNetwork), so the closure resolves it
	// per call rather than capturing a nil.
	network := &Network{}
	cacheRecheck := func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
		if network.cacheDal == nil || req.ShouldSkipCacheRead("") {
			return nil, nil
		}
		resp, err := network.cacheDal.Get(ctx, req)
		if err != nil || resp == nil {
			return nil, err
		}
		if _, off := evm.OffViewBlock(ctx, req, resp, req.EvmHead()); network.cfg != nil && network.cfg.Architecture == common.ArchitectureEvm && off {
			// A cached block at the view's number from another branch is a
			// miss, as an upstream's is (spec §7 family 2).
			resp.Release()
			return nil, nil
		}
		return resp, nil
	}
	var failsafeExecutors []*networkExecutor
	if len(nwCfg.Failsafe) > 0 {
		for _, fsCfg := range nwCfg.Failsafe {
			var cons consensusRunner
			if fsCfg.Consensus != nil {
				c, err := consensus.NewConsensus(fsCfg.Consensus, &lg, projectId)
				if err != nil {
					return nil, err
				}
				cons = c
			}
			ex, err := NewNetworkExecutor(fsCfg, &lg, cons, dynamicBlockUnavailableDelay, cacheRecheck)
			if err != nil {
				return nil, err
			}
			failsafeExecutors = append(failsafeExecutors, ex)
		}
	}

	// Catch-all no-op executor; timeout-only requests take it whatever the
	// config matches.
	noop, _ := NewNetworkExecutor(nil, &lg, nil, dynamicBlockUnavailableDelay, cacheRecheck)
	failsafeExecutors = append(failsafeExecutors, noop)

	lg.Debug().Interface("config", nwCfg.Failsafe).Msgf("created %d failsafe executors", len(failsafeExecutors))

	// Pre-compute a stable label for network: prefer alias if set, else use networkId
	netId := nwCfg.NetworkId()
	// Keep label as alias if present, else empty. Empty will render as "n/a" via Network.Label().
	var netLabel string
	if a := nwCfg.Alias; a != "" {
		netLabel = a
	}

	*network = Network{
		cfg:          nwCfg,
		logger:       &lg,
		projectId:    projectId,
		networkId:    netId,
		networkLabel: netLabel,

		appCtx:               appCtx,
		upstreamsRegistry:    upstreamsRegistry,
		metricsTracker:       metricsTracker,
		rateLimitersRegistry: rateLimitersRegistry,
		policyEngine:         policyEngine,

		inFlightRequests:  &sync.Map{},
		failsafeExecutors: failsafeExecutors,
		bareExecutor:      noop,
		initializer:       util.NewInitializer(appCtx, &lg, nil),
	}
	network.servedTipAll.label = "all"
	if upstreamsRegistry != nil {
		if ssr := upstreamsRegistry.SharedStateRegistry(); ssr != nil {
			network.sharedState = ssr
			network.servedFinalizedShared = ssr.GetCounterInt64(
				fmt.Sprintf("network/%s/%s/finalizedBlock", projectId, netId),
				evm.DefaultToleratedBlockHeadRollback,
			)
			network.tapSentShared = ssr.GetCounterInt64(
				fmt.Sprintf("network/%s/%s/tapSent", projectId, netId),
				evm.DefaultToleratedBlockHeadRollback,
			)
		}
	}
	network.headWake = make(chan struct{}, 1)
	if metricsTracker != nil {
		metricsTracker.OnHeadBenchChange(network.networkId, network.headsChanged)
	}
	if policyEngine != nil {
		policyEngine.OnEligibleChanged(network.networkId, network.headsChanged)
	}

	if nwCfg.Architecture == "" {
		nwCfg.Architecture = common.ArchitectureEvm
	}

	// Wire the architecture handler so per-network hooks dispatch correctly.
	// prepareNetwork also sets this; keeping it here means tests that construct
	// networks via NewNetwork directly get the same behavior as production.
	if handler, err := common.GetArchitectureHandler(nwCfg.Architecture); err == nil {
		network.architectureHandler = handler
	}

	if nwCfg.Architecture == common.ArchitectureEvm {
		network.pollDemand = common.NewPollDemand(nwCfg.PollDemandCooldown.Duration(), network.pollDemandChanged)
		telemetry.MetricNetworkPollDemand.WithLabelValues(projectId, network.Label()).Set(0)
	}
	if upstreamsRegistry != nil {
		upstreamsRegistry.OnNetworkUpstream(network.networkId, network.upstreamJoined)
	}

	if nwCfg.Architecture == common.ArchitectureEvm {
		// Intake, sources and taps first: trackers read their voters from
		// intake from their first message on, and intake reaches the sources.
		network.intake = newNetworkIntake(network)
		network.sources = newSourceReconciler(network)
		network.taps = indexer.NewTaps(network.logger, projectId, func(string) {
			network.pollDemand.Hold(func() bool { return len(network.taps.Demand(network.Label())) > 0 })
			network.sources.demandChanged()
			evm.DemandChanged(network)
			network.notifyLocalTapDemand()
		})
		network.mempool = mempool.New(projectId, network.Label())
		network.chainTracker = evm.StartChainTrackers(appCtx, network)
		evm.OnCheckSuspended(network, network.intake.replayRejected)
	}

	return network, nil
}

func (nr *NetworksRegistry) Bootstrap(appCtx context.Context) {
	// Auto register statically-defined networks in background (non-blocking)
	nr.project.cfgMu.RLock()
	nl := nr.project.Config.Networks
	nr.project.cfgMu.RUnlock()

	tasks := []*util.BootstrapTask{}
	for _, nwCfg := range nl {
		tasks = append(tasks, nr.buildNetworkBootstrapTask(nwCfg.NetworkId()))
	}
	nr.bg.Go(func() {
		if err := nr.initializer.ExecuteTasks(appCtx, tasks...); err != nil {
			nr.logger.Error().Err(err).Interface("status", nr.initializer.Status()).Msg("failed to bootstrap networks in background")
		} else {
			nr.logger.Info().Interface("status", nr.initializer.Status()).Msg("networks bootstrap completed")
		}
	})
}

// GetPreparedNetwork returns an already-bootstrapped network without triggering
// lazy initialization. Returns nil when the network has not been prepared.
func (nr *NetworksRegistry) GetPreparedNetwork(networkId string) *Network {
	if pn, ok := nr.preparedNetworks.Load(networkId); ok {
		return pn.(*Network)
	}
	canonicalId, ok := util.CanonicalNetworkId(networkId)
	if !ok {
		return nil
	}
	if pn, ok := nr.preparedNetworks.Load(canonicalId); ok {
		return pn.(*Network)
	}
	return nil
}

func (nr *NetworksRegistry) GetNetwork(ctx context.Context, networkId string) (*Network, error) {
	// Networks are stored only under canonical ids, so a hit needs no parse.
	if pn, ok := nr.preparedNetworks.Load(networkId); ok {
		return pn.(*Network), nil
	}

	canonicalId, ok := util.CanonicalNetworkId(networkId)
	if !ok {
		return nil, common.NewErrInvalidRequest(fmt.Errorf("invalid network id format: '%s' either use a network alias (/main/arbitrum) or a valid network id (/main/evm/42161)", networkId))
	}
	networkId = canonicalId
	if pn, ok := nr.preparedNetworks.Load(networkId); ok {
		return pn.(*Network), nil
	}

	// Schedule tasks and wait using the caller's context; tasks run on appCtx internally
	if err := nr.initializer.ExecuteTasks(ctx, nr.buildNetworkBootstrapTask(networkId)); err != nil {
		return nil, err
	}

	// If during first attempt of initialization it fails we must return err so user retries
	ntw, ok := nr.preparedNetworks.Load(networkId)
	if !ok {
		return nil, common.NewErrNetworkNotFound(networkId)
	}

	return ntw.(*Network), nil
}

func (nr *NetworksRegistry) GetNetworks() []*Network {
	networks := []*Network{}
	nr.preparedNetworks.Range(func(key, value any) bool {
		networks = append(networks, value.(*Network))
		return true
	})
	return networks
}

func (nr *NetworksRegistry) ResolveAlias(alias string) (string, string) {
	nr.aliasMu.RLock()
	entry, ok := nr.aliasToNetworkId[alias]
	nr.aliasMu.RUnlock()
	if ok {
		return entry.architecture, entry.chainID
	}
	return "", ""
}

func (nr *NetworksRegistry) buildNetworkBootstrapTask(networkId string) *util.BootstrapTask {
	return util.NewBootstrapTask(
		fmt.Sprintf("network/%s", networkId),
		func(ctx context.Context) error {
			nr.logger.Debug().Str("networkId", networkId).Msg("attempt to bootstrap network")
			nwCfg, err := nr.resolveNetworkConfig(networkId)
			if err != nil {
				// Network config resolution failed definitively (e.g., invalid format)
				return common.NewTaskFatal(err)
			}
			// passing task ctx here will cancel the task if the request is finished or the initializer is cancelled/times out
			err = nr.upstreamsRegistry.PrepareUpstreamsForNetwork(ctx, networkId)
			ups := nr.upstreamsRegistry.GetNetworkUpstreams(nr.appCtx, networkId)
			if len(ups) == 0 {
				// Warn, not Error: a network resolving to zero upstreams is
				// usually a client requesting an unsupported/lazy network (e.g.
				// an unknown chain id), which is expected and self-resolving —
				// not an operator-actionable error. The initializer's per-task
				// retry backoff (request path) already throttles how often this
				// bootstrap re-runs, so this no longer fires once per request.
				nr.logger.Warn().
					Str("projectId", nr.project.Config.Id).
					Str("networkId", networkId).
					Err(err).
					Msg("network initialization ended with zero upstreams")
			}
			if err != nil {
				// ErrNetworkNotSupported means every configured provider and
				// upstream task for this network has already reached a terminal
				// state with zero upstreams. Mark the network task fatal so
				// unsupported or lazy-requested unknown chain IDs do not stay
				// in the auto-retry loop forever.
				if common.HasErrorCode(err, common.ErrCodeNetworkNotSupported) {
					return common.NewTaskFatal(err)
				}
				return err
			}
			network, err := nr.prepareNetwork(nwCfg)
			if err != nil {
				return err
			}
			nr.preparedNetworks.Store(networkId, network)
			network.sources.start(nr.appCtx)
			err = network.Bootstrap(ctx)
			if err != nil {
				return err
			}
			nr.logger.Debug().Str("networkId", networkId).Msg("network bootstrap completed")
			return nil
		},
	)
}

func (nr *NetworksRegistry) prepareNetwork(nwCfg *common.NetworkConfig) (*Network, error) {
	if pn, ok := nr.preparedNetworks.Load(nwCfg.NetworkId()); ok {
		return pn.(*Network), nil
	}

	network, err := NewNetwork(
		nr.appCtx,
		nr.logger,
		nr.project.Config.Id,
		nwCfg,
		nr.rateLimitersRegistry,
		nr.upstreamsRegistry,
		nr.metricsTracker,
		nr.policyEngine,
	)
	if err != nil {
		return nil, err
	}

	handler, err := common.GetArchitectureHandler(nwCfg.Architecture)
	if err != nil {
		return nil, fmt.Errorf("unsupported network architecture %q: %w", nwCfg.Architecture, err)
	}
	network.architectureHandler = handler

	// Architecture-specific cache wiring. Each architecture has its own cache
	// implementation because key partitioning differs (EVM uses blockRef, SVM
	// uses commitment+slotRef). A given network gets exactly one cache.
	switch nwCfg.Architecture {
	case common.ArchitectureEvm:
		if nr.evmJsonRpcCache != nil {
			network.cacheDal = nr.evmJsonRpcCache.WithProjectId(nr.project.Config.Id)
			network.setCacheHead(nr.evmJsonRpcCache.CacheHead(network.networkId, network.EvmBlockTime))
		}
		if network.cacheHead == nil && network.followsCacheHead() {
			network.logger.Warn().Msg("evm.servedTip.followCacheHead is set, but no realtime cache policy with a TTL on a head-aware connector serves eth_getBlockByNumber(\"latest\") for this network; reads are not anchored")
		}
	case common.ArchitectureSvm:
		if nr.svmJsonRpcCache != nil {
			network.cacheDal = nr.svmJsonRpcCache.WithProjectId(nr.project.Config.Id)
		}
	}
	if nr.peerMesh != nil || nr.receiptHub != nil || nr.demandHub != nil || nr.healthHub != nil || nr.meshCfg != nil {
		network.AttachPeerMesh(nr.peerMesh, nr.meshCfg, nr.receiptHub, nr.demandHub, nr.healthHub)
	}
	// Register alias for lazy-created networks to support alias-based routing
	if nwCfg.Alias != "" {
		// SplitN limit 2: three-part SVM IDs (svm:<chain>:<cluster>) keep the
		// chain:cluster tail as the chainID half of the alias entry.
		parts := strings.SplitN(nwCfg.NetworkId(), ":", 2)
		if len(parts) == 2 {
			nr.registerAlias(nwCfg.Alias, parts[0], parts[1])
		}
	}
	return network, nil
}

// registerAlias safely registers an alias -> (architecture, chainID) mapping.
// If the alias already exists with a different target, it logs and keeps the existing one.
func (nr *NetworksRegistry) registerAlias(alias, arch, chain string) {
	if alias == "" || arch == "" || chain == "" {
		return
	}
	nr.aliasMu.Lock()
	defer nr.aliasMu.Unlock()
	if existing, ok := nr.aliasToNetworkId[alias]; ok {
		if existing.architecture != arch || existing.chainID != chain {
			nr.logger.Warn().Str("alias", alias).Str("existing", existing.architecture+":"+existing.chainID).Str("new", arch+":"+chain).Msg("skipping duplicate alias registration with different target")
		}
		return
	}
	nr.aliasToNetworkId[alias] = aliasEntry{architecture: arch, chainID: chain}
	nr.logger.Debug().Str("alias", alias).Str("networkId", arch+":"+chain).Msg("registered network alias")
}

func (nr *NetworksRegistry) resolveNetworkConfig(networkId string) (*common.NetworkConfig, error) {
	prj := nr.project

	nwCfg := prj.FindNetworkConfig(networkId)
	if nwCfg == nil {
		// Create a new config if none was found
		nwCfg = &common.NetworkConfig{}
		// SplitN limit 2: the tail keeps any further colons so SVM
		// svm:<chain>:<cluster> IDs are parsed below (s[1] = "<chain>:<cluster>").
		s := strings.SplitN(networkId, ":", 2)
		if len(s) != 2 {
			return nil, common.NewErrInvalidEvmChainId(networkId)
		}
		nwCfg.Architecture = common.NetworkArchitecture(s[0])
		switch nwCfg.Architecture {
		case common.ArchitectureEvm:
			c, e := strconv.Atoi(s[1])
			if e != nil {
				return nil, e
			}
			nwCfg.Evm = &common.EvmNetworkConfig{ChainId: int64(c)}
		case common.ArchitectureSvm:
			// s[1] is "<cluster>" (implicit solana) or "<chain>:<cluster>".
			chain, cluster := "", s[1]
			if i := strings.Index(s[1], ":"); i >= 0 {
				chain, cluster = s[1][:i], s[1][i+1:]
			}
			if cluster == "" {
				return nil, common.NewErrInvalidEvmChainId(networkId)
			}
			nwCfg.Svm = &common.SvmNetworkConfig{Chain: chain, Cluster: cluster}
		default:
			return nil, common.NewErrInvalidEvmChainId(networkId)
		}
		if err := prj.Config.SetNetworkDefaults(nwCfg); err != nil {
			return nil, err
		}
		prj.ExposeNetworkConfig(nwCfg)
	}
	return nwCfg, nil
}
