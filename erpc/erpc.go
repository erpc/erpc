package erpc

import (
	"context"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/auth"
	"github.com/erpc/erpc/clients"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/upstream"
	"github.com/rs/zerolog"
)

type ERPC struct {
	cfg               *common.Config
	projectsRegistry  *ProjectsRegistry
	adminAuthRegistry *auth.AuthRegistry
	peerMesh          *mesh.Mesh
	logger            *zerolog.Logger
}

func NewERPC(
	appCtx context.Context,
	logger *zerolog.Logger,
	sharedState data.SharedStateRegistry,
	evmJsonRpcCache *evm.EvmJsonRpcCache,
	svmJsonRpcCache *svm.SvmJsonRpcCache,
	cfg *common.Config,
) (*ERPC, error) {
	if err := common.InitializeTracing(appCtx, logger, cfg.Tracing); err != nil {
		logger.Error().Err(err).Msg("failed to initialize tracing")
	}

	rateLimitersRegistry, err := upstream.NewRateLimitersRegistry(
		appCtx,
		cfg.RateLimiters,
		logger,
	)
	if err != nil {
		return nil, err
	}

	proxyPoolRegistry, err := clients.NewProxyPoolRegistry(cfg.ProxyPools, logger)
	if err != nil {
		return nil, err
	}

	var peerMesh *mesh.Mesh
	if cfg != nil && cfg.Mesh.IsEnabled() {
		peerMesh, err = mesh.NewFromConfig(appCtx, logger, cfg.Mesh)
		if err != nil {
			return nil, err
		}
		if err := peerMesh.Start(appCtx); err != nil {
			return nil, err
		}
	}

	if peerMesh != nil {
		var sp *common.MeshStatePollersPipelineConfig
		if cfg.Mesh.Pipelines != nil {
			sp = cfg.Mesh.Pipelines.StatePollers
		}
		evmLatest := sp.EvmLatestEnabled()
		evmFin := sp.EvmFinalizedEnabled()
		svmSlots := sp.SvmSlotsEnabled()
		hmEnabled := evmLatest || evmFin || svmSlots
		followerOnly := cfg.Mesh.IsFollowerOnly()
		ssCfg := &common.SharedStateConfig{
			ClusterKey: cfg.ClusterKey,
			HeadMesh: &common.HeadMeshConfig{
				Enabled:      &hmEnabled,
				FollowerOnly: &followerOnly,
				EvmLatest:    &evmLatest,
				EvmFinalized: &evmFin,
				SvmSlots:     &svmSlots,
			},
		}
		if sp != nil {
			ssCfg.HeadMesh.LeaseTtl = sp.LeaseTtl
			ssCfg.HeadMesh.FallbackAfter = sp.FallbackAfter
			ssCfg.HeadMesh.ObserveOnly = sp.ObserveOnly
			ssCfg.HeadMesh.EvmFinalizedObserveOnly = sp.EvmFinalizedObserveOnly
			ssCfg.HeadMesh.SvmSlotsObserveOnly = sp.SvmSlotsObserveOnly
		}
		if sharedState == nil {
			sharedState = mesh.NewSharedStateRegistry(appCtx, logger, peerMesh, ssCfg)
		} else if hmEnabled && ssCfg.HeadMesh.IsObserveOnly() {
			// Dual-run shadow mode: keep the existing primary sharedState (for
			// example Redis) serving live traffic untouched while mirroring
			// head propagation over the peer mesh for side-by-side telemetry.
			shadowReg := mesh.NewSharedStateRegistry(appCtx, logger, peerMesh, ssCfg)
			if shadowHM, ok := shadowReg.(data.HeadMeshRegistry); ok {
				sharedState = mesh.WithShadowHeadMesh(sharedState, shadowHM)
			}
		} else if hmEnabled {
			// Active Peer Mesh Head Mesh alongside durable SharedStateRegistry:
			// keep counters (operator cordons, watermarks) and explicit timing
			// budgets on the configured primary sharedState while routing Head
			// Mesh leases and live head broadcasts over the peer mesh.
			activeReg := mesh.NewSharedStateRegistry(appCtx, logger, peerMesh, ssCfg)
			if activeHM, ok := activeReg.(data.HeadMeshRegistry); ok {
				sharedState = mesh.WithActiveHeadMesh(sharedState, activeHM)
			}
		}
	}

	if sharedState == nil {
		cfg := &common.SharedStateConfig{
			Connector: &common.ConnectorConfig{
				Driver: "memory",
				Memory: &common.MemoryConnectorConfig{
					MaxItems: 100_000, MaxTotalSize: "1GB",
				},
			},
		}
		err = cfg.SetDefaults(cfg.ClusterKey)
		if err != nil {
			if peerMesh != nil {
				_ = peerMesh.Close()
			}
			return nil, err
		}
		sharedState, err = data.NewSharedStateRegistry(appCtx, logger, cfg)
		if err != nil {
			if peerMesh != nil {
				_ = peerMesh.Close()
			}
			return nil, err
		}
	}
	vendorsRegistry := thirdparty.NewVendorsRegistry()
	projectRegistry, err := NewProjectsRegistry(
		appCtx,
		logger,
		cfg.Projects,
		sharedState,
		evmJsonRpcCache,
		svmJsonRpcCache,
		rateLimitersRegistry,
		vendorsRegistry,
		proxyPoolRegistry,
		cfg.UserScript,
	)
	if err != nil {
		return nil, err
	}
	projectRegistry.SetLogClientIP(cfg.Server != nil && cfg.Server.LogClientIP != nil && *cfg.Server.LogClientIP)

	if peerMesh != nil || (cfg != nil && cfg.Mesh != nil) {
		projectRegistry.AttachPeerMesh(peerMesh, cfg.Mesh)
	}

	var adminAuthRegistry *auth.AuthRegistry
	if cfg.Admin != nil && cfg.Admin.Auth != nil {
		adminAuthRegistry, err = auth.NewAuthRegistry(appCtx, logger, "admin", cfg.Admin.Auth, rateLimitersRegistry)
		if err != nil {
			return nil, err
		}
	}

	// Shutdown tracing and peer mesh after appCtx is finished/cancelled
	go func() { // #nosec G118 -- intentional: appCtx is already done; background is correct for shutdown
		<-appCtx.Done()
		if peerMesh != nil {
			if err := peerMesh.Close(); err != nil {
				logger.Error().Err(err).Msg("failed to close peer mesh")
			}
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := common.ShutdownTracing(shutdownCtx); err != nil {
			logger.Error().Err(err).Msg("failed to shutdown tracer provider")
		}
	}()

	return &ERPC{
		cfg:               cfg,
		projectsRegistry:  projectRegistry,
		adminAuthRegistry: adminAuthRegistry,
		peerMesh:          peerMesh,
		logger:            logger,
	}, nil
}

func (e *ERPC) PeerMesh() *mesh.Mesh {
	return e.peerMesh
}

func (e *ERPC) Bootstrap(ctx context.Context) {
	e.projectsRegistry.Bootstrap(ctx)
}

func (e *ERPC) GetNetwork(ctx context.Context, projectId string, networkId string) (*Network, error) {
	prj, err := e.GetProject(projectId)
	if err != nil {
		return nil, err
	}

	return prj.GetNetwork(ctx, networkId)
}

func (e *ERPC) GetProject(projectId string) (*PreparedProject, error) {
	return e.projectsRegistry.GetProject(projectId)
}

func (e *ERPC) GetProjects() []*PreparedProject {
	return e.projectsRegistry.GetAll()
}

// wait waits, once the app ctx ended, until no goroutine of any project's
// networks or upstreams runs (NetworksRegistry.wait,
// UpstreamsRegistry.Wait).
func (e *ERPC) wait() {
	for _, p := range e.GetProjects() {
		p.networksRegistry.wait()
		p.upstreamsRegistry.Wait()
	}
}
