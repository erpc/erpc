package mesh

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	redistransport "github.com/erpc/erpc/mesh/transport/redis"
	"github.com/erpc/erpc/telemetry"
	"github.com/rs/zerolog"
)

// NewFromConfig builds a fully wired Mesh (Discoverer + Transport + Prometheus
// metrics hooks) from a validated common.MeshConfig.
func NewFromConfig(ctx context.Context, logger *zerolog.Logger, cfg *common.MeshConfig) (*Mesh, error) {
	if !cfg.IsEnabled() {
		return nil, nil
	}
	self := discovery.Peer{
		ID:           resolveInstanceID(cfg.InstanceId),
		Addr:         strings.TrimSpace(cfg.Advertise),
		Region:       strings.TrimSpace(cfg.Region),
		Zone:         strings.TrimSpace(cfg.Zone),
		FollowerOnly: cfg.IsFollowerOnly(),
		Ready:        true,
	}

	var tr transport.Transport
	var err error

	driver := "direct"
	if cfg.Transport != nil && cfg.Transport.Driver != "" {
		driver = strings.ToLower(strings.TrimSpace(cfg.Transport.Driver))
	}

	switch driver {
	case "direct":
		disc, derr := buildDiscoverer(cfg, self.Region, logger)
		if derr != nil {
			return nil, derr
		}
		var tlsSrv, tlsCli *tls.Config
		if cfg.TLS != nil && cfg.TLS.Enabled {
			tc, terr := common.CreateTLSConfig(cfg.TLS)
			if terr != nil {
				return nil, fmt.Errorf("mesh tls config: %w", terr)
			}
			if tc.MinVersion == 0 {
				tc.MinVersion = tls.VersionTLS12
			}
			tlsSrv = tc.Clone()
			tlsCli = tc.Clone()
			// Enforce mutual TLS on the listener whenever a CA pool is configured
			// so unauthenticated clients without a trusted peer cert are rejected.
			if tlsSrv.RootCAs != nil {
				tlsSrv.ClientCAs = tlsSrv.RootCAs
				tlsSrv.ClientAuth = tls.RequireAndVerifyClientCert
			}
		}
		var token string
		if cfg.Auth != nil {
			token = cfg.Auth.Token
		}
		dcfg := cfg.Transport.Direct
		opts := direct.Options{
			Self:            self,
			Listen:          cfg.Listen,
			Advertise:       cfg.Advertise,
			AuthToken:       token,
			TLSServerConfig: tlsSrv,
			TLSClientConfig: tlsCli,
			Discoverer:      disc,
			Logger:          logger,
			OnTransportOp: func(op, outcome string, dur time.Duration) {
				telemetry.CounterHandle(telemetry.MetricMeshTransportRequestsTotal, op, outcome).Inc()
				if dur > 0 {
					telemetry.MetricMeshTransportDurationSeconds.WithLabelValues(op, outcome).Observe(dur.Seconds())
				}
			},
			OnPeerEvent: func(event string) {
				telemetry.CounterHandle(telemetry.MetricMeshPeerEventsTotal, event).Inc()
			},
		}
		if dcfg != nil {
			opts.RequestTimeout = dcfg.RequestTimeout.Duration()
			opts.CrossRegionTimeout = dcfg.CrossRegionTimeout.Duration()
			opts.PushTimeout = dcfg.PushTimeout.Duration()
			opts.MaxPushBytes = dcfg.MaxPushBytes
			opts.MaxStoreBytes = dcfg.MaxStoreBytes
			opts.DirectFanoutLimit = dcfg.DirectFanoutLimit
			opts.GossipFanout = dcfg.GossipFanout
			opts.CircuitBreakerThreshold = dcfg.CircuitBreakerThreshold
			opts.CircuitBreakerCooldown = dcfg.CircuitBreakerCooldown.Duration()
		}
		tr, err = direct.New(opts)
		if err != nil {
			return nil, err
		}

	case "redis":
		if cfg.Transport == nil || cfg.Transport.Redis == nil || cfg.Transport.Redis.Connector == nil {
			return nil, fmt.Errorf("mesh redis transport requires transport.redis.connector")
		}
		rcfg := cfg.Transport.Redis
		conn, cerr := data.NewConnector(ctx, logger, rcfg.Connector)
		if cerr != nil {
			return nil, fmt.Errorf("mesh redis connector: %w", cerr)
		}
		backend, ok := resolveRedisBackend(conn)
		if !ok {
			return nil, fmt.Errorf("mesh redis transport requires a redis connector")
		}
		tr, err = redistransport.New(redistransport.Options{
			Self:           self,
			Backend:        backend,
			KeyPrefix:      rcfg.KeyPrefix,
			RequestTimeout: rcfg.RequestTimeout.Duration(),
			Logger:         logger,
		})
		if err != nil {
			return nil, err
		}

	default:
		return nil, fmt.Errorf("unsupported mesh transport driver %q", driver)
	}

	return New(Options{
		Transport:    tr,
		FollowerOnly: cfg.IsFollowerOnly(),
		Logger:       logger,
		Metrics: MetricsHooks{
			OnTopicMessage: func(topic, direction, outcome string) {
				telemetry.CounterHandle(telemetry.MetricMeshTopicMessagesTotal, topic, direction, outcome).Inc()
			},
			OnStoreRequest: func(namespace, direction, outcome string, dur time.Duration) {
				telemetry.CounterHandle(telemetry.MetricMeshStoreRequestsTotal, namespace, direction, outcome).Inc()
				if direction == "client" {
					telemetry.MetricMeshStoreDurationSeconds.WithLabelValues(namespace, outcome).Observe(dur.Seconds())
				}
			},
			OnPeersActive: func(scope string, count int) {
				telemetry.MetricMeshPeersActive.WithLabelValues(scope).Set(float64(count))
			},
		},
	})
}

func buildDiscoverer(cfg *common.MeshConfig, defaultRegion string, logger *zerolog.Logger) (discovery.Discoverer, error) {
	if cfg.Discovery == nil || cfg.Discovery.Driver == "" || cfg.Discovery.Driver == "static" {
		var peers []discovery.Peer
		if cfg.Discovery != nil && cfg.Discovery.Static != nil {
			for _, sp := range cfg.Discovery.Static.Peers {
				if sp == nil || strings.TrimSpace(sp.Addr) == "" {
					continue
				}
				reg := sp.Region
				if reg == "" {
					reg = defaultRegion
				}
				peers = append(peers, discovery.Peer{
					ID:     sp.ID,
					Addr:   sp.Addr,
					Region: reg,
					Zone:   sp.Zone,
					Ready:  true,
				})
			}
		}
		return discovery.NewStaticDiscoverer(peers), nil
	}

	switch cfg.Discovery.Driver {
	case "dns":
		if cfg.Discovery.DNS == nil {
			return nil, fmt.Errorf("mesh.discovery.dns config is required")
		}
		return discovery.NewDNSDiscoverer(discovery.DNSOptions{
			Hostname:        cfg.Discovery.DNS.Hostname,
			Port:            cfg.Discovery.DNS.Port,
			RecordType:      cfg.Discovery.DNS.RecordType,
			Region:          defaultRegion,
			RefreshInterval: cfg.Discovery.RefreshInterval.Duration(),
			Logger:          logger,
		})
	case "kubernetes":
		if cfg.Discovery.Kubernetes == nil {
			return nil, fmt.Errorf("mesh.discovery.kubernetes config is required")
		}
		k := cfg.Discovery.Kubernetes
		return discovery.NewKubernetesDiscoverer(discovery.KubernetesOptions{
			APIServer:       k.APIServer,
			Namespace:       k.Namespace,
			Service:         k.Service,
			LabelSelector:   k.LabelSelector,
			PortName:        k.PortName,
			Port:            k.Port,
			Region:          defaultRegion,
			RefreshInterval: cfg.Discovery.RefreshInterval.Duration(),
			Logger:          logger,
		})
	default:
		return nil, fmt.Errorf("unsupported mesh discovery driver %q", cfg.Discovery.Driver)
	}
}

func resolveInstanceID(configured string) string {
	if id := strings.TrimSpace(configured); id != "" {
		return id
	}
	for _, env := range []string{"INSTANCE_ID", "POD_NAME", "HOSTNAME"} {
		if id := strings.TrimSpace(os.Getenv(env)); id != "" {
			return id
		}
	}
	if hn, err := os.Hostname(); err == nil {
		if hn = strings.TrimSpace(hn); hn != "" {
			return hn
		}
	}
	return "erpc-node"
}

type connectorUnwrapper interface {
	Unwrap() data.Connector
}

// redisMeshBackend preserves a FailsafeConnector wrapper for Get/Set policies
// while delegating Redis-only pub/sub and lease operations to the underlying
// Redis backend.
type redisMeshBackend struct {
	kv  data.Connector
	raw redistransport.Backend
}

func (b *redisMeshBackend) Get(ctx context.Context, index, partitionKey, rangeKey string, metadata interface{}) ([]byte, error) {
	return b.kv.Get(ctx, index, partitionKey, rangeKey, metadata)
}

func (b *redisMeshBackend) Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error {
	return b.kv.Set(ctx, partitionKey, rangeKey, value, ttl)
}

func (b *redisMeshBackend) PublishRaw(ctx context.Context, channel string, payload []byte) error {
	return b.raw.PublishRaw(ctx, channel, payload)
}

func (b *redisMeshBackend) SubscribeRaw(ctx context.Context, channel string) (<-chan []byte, func(), error) {
	return b.raw.SubscribeRaw(ctx, channel)
}

func (b *redisMeshBackend) TryAcquireHeadLease(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	return b.raw.TryAcquireHeadLease(ctx, key, owner, ttl)
}

func resolveRedisBackend(conn data.Connector) (redistransport.Backend, bool) {
	if conn == nil {
		return nil, false
	}
	if b, ok := conn.(redistransport.Backend); ok {
		return b, true
	}
	cur := conn
	for {
		u, ok := cur.(connectorUnwrapper)
		if !ok {
			return nil, false
		}
		inner := u.Unwrap()
		if inner == nil || inner == cur {
			return nil, false
		}
		if b, ok := inner.(redistransport.Backend); ok {
			return &redisMeshBackend{kv: conn, raw: b}, true
		}
		cur = inner
	}
}
