package erpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/architecture/svm"
	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/consensus"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/upstream"
	"github.com/erpc/erpc/util"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog"
)

func Init(
	appCtx context.Context,
	cfg *common.Config,
	logger zerolog.Logger,
) error {
	//
	// 1) Set the right log level depending on the configuration
	//
	level, err := zerolog.ParseLevel(cfg.LogLevel)
	if err != nil {
		logger.Warn().Msgf("invalid log level '%s', defaulting to 'debug': %s", cfg.LogLevel, err)
		level = zerolog.DebugLevel
	} else {
		logger = logger.Level(level)
	}

	if logger.GetLevel() <= zerolog.InfoLevel {
		finalCfgJson, err := common.SonicCfg.Marshal(cfg)
		if err != nil {
			logger.Warn().Msgf("failed to marshal final configuration for tracing: %v", err)
		} else {
			logger.Info().RawJSON("config", finalCfgJson).Msg("")
		}
	}

	//
	// 2) Apply the metrics configuration and register the exposed metrics
	//
	// Metrics are defined unregistered at package init and registered here:
	// Prometheus freezes a family's label-set hash for the life of the registry,
	// so label and bucket customizations have to be resolved before the first
	// registration, and a family dropped by a customization is simply never
	// registered.
	// Two very different failures come back through this one error and they do
	// not deserve the same severity. A malformed customization entry
	// stops registration before it starts, so no eRPC family reaches /metrics —
	// an outage worth paging on. A bad histogramBuckets value only substitutes
	// the default buckets, leaving every family registered — a config mistake,
	// not an outage. The CLI rejects both in MetricsConfig.Validate, but Init is
	// public and a caller assembling a *common.Config by hand reaches here. The
	// error names the offending field either way.
	if err := telemetry.Configure(cfg.Metrics.TelemetryOptions()); err != nil {
		if errors.Is(err, telemetry.ErrNothingRegistered) {
			logger.Error().Err(err).Msg("failed to apply metrics configuration; no metric families are registered")
		} else {
			logger.Warn().Err(err).Msg("failed to apply metrics configuration; falling back to default histogram buckets")
		}
	}
	if cfg.Metrics != nil && len(cfg.Metrics.Customizations) > 0 {
		exposed, total := telemetry.ExposedFamilyCount()
		logger.Info().
			Int("customizations", len(cfg.Metrics.Customizations)).
			Int("exposed", exposed).
			Int("total", total).
			Msg("metric customizations applied")
		// A subject that matches nothing does nothing, so a typo'd metric name is
		// otherwise invisible until someone notices the series never appeared.
		if unmatched := telemetry.UnmatchedSubjects(); len(unmatched) > 0 {
			logger.Warn().
				Strs("subjects", unmatched).
				Msg("metrics.customizations subjects match no known metric family; check for typos")
		}
		// A rule aimed at a family that cannot honor it is likewise silent.
		if ignored := telemetry.IgnoredCustomizations(); len(ignored) > 0 {
			logger.Warn().
				Strs("rules", ignored).
				Msg("some metrics.customizations rules do not apply to the family they name")
		}
	}

	// Let admin uncordon clear consensus sit-out state without an upstream →
	// consensus import. Scoped by project: same-ID upstreams in different
	// projects keep independent sit-outs.
	upstream.SetSitoutResetHook(consensus.ResetSitout)

	// Install a global networkId -> alias resolver so network-labeled metrics from
	// components that only know the raw networkId (e.g. the gRPC cache connector,
	// which discovers networks by chainId) use the same alias as every other metric.
	if cfg != nil {
		aliasByNetworkId := make(map[string]string)
		for _, p := range cfg.Projects {
			if p == nil {
				continue
			}
			for _, n := range p.Networks {
				if n != nil && n.Evm != nil && n.Evm.ChainId != 0 && n.Alias != "" {
					aliasByNetworkId[util.EvmNetworkId(n.Evm.ChainId)] = n.Alias
				}
			}
		}
		if len(aliasByNetworkId) > 0 {
			common.SetNetworkAliasResolver(func(networkId string) string { return aliasByNetworkId[networkId] })
		}
	}

	//
	// 3) Initialize eRPC
	//
	logger.Info().Msg("initializing eRPC core")
	cfg.ApplyMemoryPurgeKeyDefaults()
	// A signal starts the HTTP drain. Requests still need the pollers,
	// caches and shared state until the last handler finishes.
	coreCtx, stopCore := context.WithCancel(context.WithoutCancel(appCtx))
	defer stopCore()
	stopStartupCancel := context.AfterFunc(appCtx, stopCore)
	defer stopStartupCancel()

	var evmJsonRpcCache *evm.EvmJsonRpcCache
	var svmJsonRpcCache *svm.SvmJsonRpcCache
	var sharedState data.SharedStateRegistry
	if cfg.Database != nil {
		if cfg.Database.EvmJsonRpcCache != nil {
			evmJsonRpcCache, err = evm.NewEvmJsonRpcCache(coreCtx, &logger, cfg.Database.EvmJsonRpcCache)
			if err != nil {
				logger.Warn().Msgf("failed to initialize evm json rpc cache: %v", err)
			}
		}
		if cfg.Database.SvmJsonRpcCache != nil {
			svmJsonRpcCache, err = svm.NewSvmJsonRpcCache(coreCtx, &logger, cfg.Database.SvmJsonRpcCache)
			if err != nil {
				logger.Warn().Msgf("failed to initialize svm json rpc cache: %v", err)
			}
		}
		if cfg.Database.SharedState != nil {
			sharedState, err = data.NewSharedStateRegistry(coreCtx, &logger, cfg.Database.SharedState)
			if err != nil {
				logger.Warn().Msgf("failed to initialize shared state registry: %v", err)
			}
		}
	}
	erpcInstance, err := NewERPC(coreCtx, &logger, sharedState, evmJsonRpcCache, svmJsonRpcCache, cfg)
	if err != nil {
		return err
	}

	// Keep startup cancellable until we are ready to serve.
	if !stopStartupCancel() {
		return nil
	}

	// Bootstrap core before starting servers so routes are ready
	erpcInstance.Bootstrap(coreCtx)

	//
	// 4) Expose Transports
	//
	logger.Info().Msg("initializing transports")
	// Closed when the HTTP server has finished draining after appCtx is
	// cancelled; nil (never waited on) when no HTTP server is configured.
	var httpDrained <-chan struct{}
	if cfg.Server != nil {
		httpServer, err := NewHttpServer(appCtx, &logger, cfg.Server, cfg.HealthCheck, cfg.Admin, erpcInstance)
		if err != nil {
			return err
		}
		httpDrained = httpServer.drained
		go func() {
			if err := httpServer.Start(&logger); err != nil {
				if err != http.ErrServerClosed {
					logger.Error().Msgf("failed to start http server: %v", err)
					util.OsExit(util.ExitCodeHttpServerFailed)
				}
			}
		}()
	}
	if cfg.Server != nil && cfg.Server.GrpcEnabled != nil && *cfg.Server.GrpcEnabled && !grpcSharesHttpV4(cfg.Server) {
		grpcServer, err := NewGrpcServer(appCtx, &logger, cfg.Server, erpcInstance)
		if err != nil {
			return err
		}
		go func() {
			if err := grpcServer.Start(&logger); err != nil {
				logger.Error().Msgf("failed to start gRPC server: %v", err)
				util.OsExit(util.ExitCodeHttpServerFailed)
			}
		}()
	}
	var metricsSrv *http.Server
	if cfg.Metrics != nil && cfg.Metrics.Enabled != nil && *cfg.Metrics.Enabled {
		if cfg.Metrics.ErrorLabelMode != "" {
			common.SetErrorLabelMode(cfg.Metrics.ErrorLabelMode)
		}
		if cfg.Metrics.Port == nil {
			return fmt.Errorf("metrics.port is not configured")
		}
		// Bind exactly where metrics.hostV4/hostV6 + listenV4/listenV6 say, the
		// way the main server honours its server.* keys: a loopback host must
		// keep /metrics off the LAN. One http.Server serves both listeners.
		var metricsListeners []net.Listener
		closeMetricsListeners := func() {
			for _, ln := range metricsListeners {
				_ = ln.Close()
			}
		}
		// JoinHostPort brackets an IPv6 literal itself, so accept both the
		// defaults' "[::]" and a bare "::1" without doubling the brackets.
		listen := func(network, host string) error {
			addr := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(*cfg.Metrics.Port))
			ln, err := net.Listen(network, addr)
			if err != nil {
				closeMetricsListeners()
				return fmt.Errorf("failed to listen for metrics on %s: %w", addr, err)
			}
			logger.Info().Msgf("starting metrics server on %s", addr)
			metricsListeners = append(metricsListeners, ln)
			return nil
		}
		if cfg.Metrics.ListenV4 != nil && *cfg.Metrics.ListenV4 {
			if cfg.Metrics.HostV4 == nil {
				return fmt.Errorf("metrics.listenV4 is true but metrics.hostV4 is not configured")
			}
			if err := listen("tcp4", *cfg.Metrics.HostV4); err != nil {
				return err
			}
		}
		if cfg.Metrics.ListenV6 != nil && *cfg.Metrics.ListenV6 {
			if cfg.Metrics.HostV6 == nil {
				closeMetricsListeners()
				return fmt.Errorf("metrics.listenV6 is true but metrics.hostV6 is not configured")
			}
			if err := listen("tcp6", *cfg.Metrics.HostV6); err != nil {
				return err
			}
		}
		if len(metricsListeners) == 0 {
			return fmt.Errorf("metrics.enabled is true but neither metrics.listenV4 nor metrics.listenV6 is set")
		}
		// No appCtx BaseContext: scrapes keep working after SIGTERM, until the
		// shutdown below.
		metricsSrv = &http.Server{
			// promhttp.Handler() with the gatherer wrapped, so drop customizations
			// also govern the stock collectors the manager does not own.
			Handler: promhttp.InstrumentMetricHandler(
				prometheus.DefaultRegisterer,
				promhttp.HandlerFor(telemetry.Gatherer(prometheus.DefaultGatherer), promhttp.HandlerOpts{}),
			),
			ReadHeaderTimeout: 10 * time.Second,
		}
		for _, ln := range metricsListeners {
			go func(ln net.Listener) {
				if err := metricsSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
					logger.Error().Msgf("error starting metrics server on %s: %s", ln.Addr(), err)
					util.OsExit(util.ExitCodeHttpServerFailed)
				}
			}(ln)
		}
	}

	// Wait until the context is cancelled, then for the http server to finish
	// draining (waitBeforeShutdown, then Shutdown with its 30s budget) — main
	// exits as soon as Init returns, which would kill every request still in
	// flight — and only then give exporters waitAfterShutdown to flush. The
	// metrics server stays up through all of it, so the scrapes inside
	// waitAfterShutdown see every increment made during the drain.
	<-appCtx.Done()
	logger.Info().Msg("shutting down gracefully...")
	if httpDrained != nil {
		<-httpDrained
	}
	stopCore()
	// Flush buffered integrity forensics before the process goes away; the S3
	// exporter otherwise loses everything written since its last interval.
	// Runs after the drain so catches recorded by its last requests are kept.
	evm.CloseIntegrityExporters()
	if cfg.Server != nil && cfg.Server.WaitAfterShutdown != nil {
		time.Sleep(cfg.Server.WaitAfterShutdown.Duration())
	}
	// CloseAll waits for in-flight consensus analyzers, then flushes exporters.
	// Fire-and-forget rounds outlive HTTP shutdown and still export misbehavior.
	// Bound the wait: one hung analyzer must not block process exit while the
	// metrics server stays up (review finding). 5s matches the metrics drain.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	consensus.CloseAll(closeCtx)
	if metricsSrv != nil {
		logger.Info().Msg("shutting down metrics server...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := metricsSrv.Shutdown(shutdownCtx); err != nil {
			logger.Error().Msgf("metrics server forced to shutdown: %s", err)
		} else {
			logger.Info().Msg("metrics server stopped")
		}
	}

	return nil
}
