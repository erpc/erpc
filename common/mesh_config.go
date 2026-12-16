package common

import (
	"fmt"
	"strings"
	"time"
)

// MeshConfig enables the opt-in generic peer-to-peer mesh across eRPC instances.
// Discovery (static, dns, kubernetes), transport (direct HTTP/2 or redis fallback),
// and domain pipelines (chain tracker, state pollers, health hints) are decoupled.
type MeshConfig struct {
	Enabled      *bool                `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	InstanceId   string               `yaml:"instanceId,omitempty" json:"instanceId,omitempty"`
	Region       string               `yaml:"region,omitempty" json:"region,omitempty"`
	Zone         string               `yaml:"zone,omitempty" json:"zone,omitempty"`
	Listen       string               `yaml:"listen,omitempty" json:"listen,omitempty"`
	Advertise    string               `yaml:"advertise,omitempty" json:"advertise,omitempty"`
	FollowerOnly *bool                `yaml:"followerOnly,omitempty" json:"followerOnly,omitempty"`
	Auth         *MeshAuthConfig      `yaml:"auth,omitempty" json:"auth,omitempty"`
	TLS          *TLSConfig           `yaml:"tls,omitempty" json:"tls,omitempty"`
	Discovery    *MeshDiscoveryConfig `yaml:"discovery,omitempty" json:"discovery,omitempty"`
	Transport    *MeshTransportConfig `yaml:"transport,omitempty" json:"transport,omitempty"`
	Pipelines    *MeshPipelinesConfig `yaml:"pipelines,omitempty" json:"pipelines,omitempty"`
}

func (m *MeshConfig) IsEnabled() bool {
	return m != nil && m.Enabled != nil && *m.Enabled
}

func (m *MeshConfig) IsFollowerOnly() bool {
	return m != nil && m.FollowerOnly != nil && *m.FollowerOnly
}

type MeshAuthConfig struct {
	Token string `yaml:"token,omitempty" json:"token,omitempty"`
}

func (a *MeshAuthConfig) MarshalJSON() ([]byte, error) {
	if a == nil {
		return []byte("null"), nil
	}
	token := ""
	if a.Token != "" {
		token = "REDACTED"
	}
	return SonicCfg.Marshal(map[string]any{
		"token": token,
	})
}

func (a *MeshAuthConfig) MarshalYAML() (interface{}, error) {
	if a == nil {
		return nil, nil
	}
	token := ""
	if a.Token != "" {
		token = "REDACTED"
	}
	return map[string]any{
		"token": token,
	}, nil
}

type MeshDiscoveryConfig struct {
	Driver          string                    `yaml:"driver,omitempty" json:"driver,omitempty"` // "static" | "dns" | "kubernetes"
	RefreshInterval Duration                  `yaml:"refreshInterval,omitempty" json:"refreshInterval,omitempty" tstype:"Duration"`
	Static          *MeshStaticDiscovery      `yaml:"static,omitempty" json:"static,omitempty"`
	DNS             *MeshDNSDiscovery         `yaml:"dns,omitempty" json:"dns,omitempty"`
	Kubernetes      *MeshKubernetesDiscovery  `yaml:"kubernetes,omitempty" json:"kubernetes,omitempty"`
}

type MeshStaticDiscovery struct {
	Peers []*MeshStaticPeer `yaml:"peers,omitempty" json:"peers,omitempty"`
}

type MeshStaticPeer struct {
	ID     string `yaml:"id,omitempty" json:"id,omitempty"`
	Addr   string `yaml:"addr,omitempty" json:"addr,omitempty"`
	Region string `yaml:"region,omitempty" json:"region,omitempty"`
	Zone   string `yaml:"zone,omitempty" json:"zone,omitempty"`
}

type MeshDNSDiscovery struct {
	Hostname   string `yaml:"hostname,omitempty" json:"hostname,omitempty"`
	Port       int    `yaml:"port,omitempty" json:"port,omitempty"`
	RecordType string `yaml:"recordType,omitempty" json:"recordType,omitempty"` // "a" | "srv"
}

type MeshKubernetesDiscovery struct {
	APIServer     string `yaml:"apiServer,omitempty" json:"apiServer,omitempty"`
	Namespace     string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Service       string `yaml:"service,omitempty" json:"service,omitempty"`
	LabelSelector string `yaml:"labelSelector,omitempty" json:"labelSelector,omitempty"`
	PortName      string `yaml:"portName,omitempty" json:"portName,omitempty"`
	Port          int    `yaml:"port,omitempty" json:"port,omitempty"`
}

type MeshTransportConfig struct {
	Driver string                    `yaml:"driver,omitempty" json:"driver,omitempty"` // "direct" (default) | "redis"
	Direct *MeshDirectTransportConfig `yaml:"direct,omitempty" json:"direct,omitempty"`
	Redis  *MeshRedisTransportConfig  `yaml:"redis,omitempty" json:"redis,omitempty"`
}

type MeshDirectTransportConfig struct {
	RequestTimeout          Duration `yaml:"requestTimeout,omitempty" json:"requestTimeout,omitempty" tstype:"Duration"`
	CrossRegionTimeout      Duration `yaml:"crossRegionTimeout,omitempty" json:"crossRegionTimeout,omitempty" tstype:"Duration"`
	PushTimeout             Duration `yaml:"pushTimeout,omitempty" json:"pushTimeout,omitempty" tstype:"Duration"`
	MaxPushBytes            int      `yaml:"maxPushBytes,omitempty" json:"maxPushBytes,omitempty"`
	MaxStoreBytes           int      `yaml:"maxStoreBytes,omitempty" json:"maxStoreBytes,omitempty"`
	DirectFanoutLimit       int      `yaml:"directFanoutLimit,omitempty" json:"directFanoutLimit,omitempty"`
	GossipFanout            int      `yaml:"gossipFanout,omitempty" json:"gossipFanout,omitempty"`
	CircuitBreakerThreshold int      `yaml:"circuitBreakerThreshold,omitempty" json:"circuitBreakerThreshold,omitempty"`
	CircuitBreakerCooldown  Duration `yaml:"circuitBreakerCooldown,omitempty" json:"circuitBreakerCooldown,omitempty" tstype:"Duration"`
}

type MeshRedisTransportConfig struct {
	KeyPrefix      string           `yaml:"keyPrefix,omitempty" json:"keyPrefix,omitempty"`
	RequestTimeout Duration         `yaml:"requestTimeout,omitempty" json:"requestTimeout,omitempty" tstype:"Duration"`
	Connector      *ConnectorConfig `yaml:"connector,omitempty" json:"connector,omitempty"`
}

type MeshPipelinesConfig struct {
	ChainTracker *MeshChainTrackerPipelineConfig `yaml:"chainTracker,omitempty" json:"chainTracker,omitempty"`
	StatePollers *MeshStatePollersPipelineConfig `yaml:"statePollers,omitempty" json:"statePollers,omitempty"`
	HealthHints  *MeshHealthHintsPipelineConfig  `yaml:"healthHints,omitempty" json:"healthHints,omitempty"`
}

type MeshChainTrackerPipelineConfig struct {
	Enabled          *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ObserveOnly      *bool    `yaml:"observeOnly,omitempty" json:"observeOnly,omitempty"`
	ServeHeldAnswers *bool    `yaml:"serveHeldAnswers,omitempty" json:"serveHeldAnswers,omitempty"`
	Scope            string   `yaml:"scope,omitempty" json:"scope,omitempty"` // "region" | "global"
	ReceiptsTtl      Duration `yaml:"receiptsTtl,omitempty" json:"receiptsTtl,omitempty" tstype:"Duration"`
}

func (c *MeshChainTrackerPipelineConfig) IsEnabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

func (c *MeshChainTrackerPipelineConfig) IsObserveOnly() bool {
	return c != nil && c.ObserveOnly != nil && *c.ObserveOnly
}

func (c *MeshChainTrackerPipelineConfig) ServesHeldAnswers() bool {
	return c == nil || c.ServeHeldAnswers == nil || *c.ServeHeldAnswers
}

type MeshStatePollersPipelineConfig struct {
	Enabled                 *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ObserveOnly             *bool    `yaml:"observeOnly,omitempty" json:"observeOnly,omitempty"`
	EvmLatest               *bool    `yaml:"evmLatest,omitempty" json:"evmLatest,omitempty"`
	EvmFinalized            *bool    `yaml:"evmFinalized,omitempty" json:"evmFinalized,omitempty"`
	EvmFinalizedObserveOnly *bool    `yaml:"evmFinalizedObserveOnly,omitempty" json:"evmFinalizedObserveOnly,omitempty"`
	SvmSlots                *bool    `yaml:"svmSlots,omitempty" json:"svmSlots,omitempty"`
	SvmSlotsObserveOnly     *bool    `yaml:"svmSlotsObserveOnly,omitempty" json:"svmSlotsObserveOnly,omitempty"`
	DemandHeartbeats        *bool    `yaml:"demandHeartbeats,omitempty" json:"demandHeartbeats,omitempty"`
	LeaseTtl                Duration `yaml:"leaseTtl,omitempty" json:"leaseTtl,omitempty" tstype:"Duration"`
	FallbackAfter           Duration `yaml:"fallbackAfter,omitempty" json:"fallbackAfter,omitempty" tstype:"Duration"`
}

func (c *MeshStatePollersPipelineConfig) IsEnabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

func (c *MeshStatePollersPipelineConfig) IsObserveOnly() bool {
	return c != nil && c.ObserveOnly != nil && *c.ObserveOnly
}

func (c *MeshStatePollersPipelineConfig) IsEvmFinalizedObserveOnly() bool {
	if c != nil && c.EvmFinalizedObserveOnly != nil {
		return *c.EvmFinalizedObserveOnly
	}
	return c.IsObserveOnly()
}

func (c *MeshStatePollersPipelineConfig) IsSvmSlotsObserveOnly() bool {
	if c != nil && c.SvmSlotsObserveOnly != nil {
		return *c.SvmSlotsObserveOnly
	}
	return c.IsObserveOnly()
}

func (c *MeshStatePollersPipelineConfig) EvmLatestEnabled() bool {
	return c.IsEnabled() && (c == nil || c.EvmLatest == nil || *c.EvmLatest)
}

func (c *MeshStatePollersPipelineConfig) EvmFinalizedEnabled() bool {
	return c.IsEnabled() && (c == nil || c.EvmFinalized == nil || *c.EvmFinalized)
}

func (c *MeshStatePollersPipelineConfig) SvmSlotsEnabled() bool {
	return c.IsEnabled() && (c == nil || c.SvmSlots == nil || *c.SvmSlots)
}

func (c *MeshStatePollersPipelineConfig) DemandHeartbeatsEnabled() bool {
	return c.IsEnabled() && (c == nil || c.DemandHeartbeats == nil || *c.DemandHeartbeats)
}

type MeshHealthHintsPipelineConfig struct {
	Enabled         *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	ObserveOnly     *bool    `yaml:"observeOnly,omitempty" json:"observeOnly,omitempty"`
	PublishInterval Duration `yaml:"publishInterval,omitempty" json:"publishInterval,omitempty" tstype:"Duration"`
	CordonTtl       Duration `yaml:"cordonTtl,omitempty" json:"cordonTtl,omitempty" tstype:"Duration"`
	RangeLimitTtl   Duration `yaml:"rangeLimitTtl,omitempty" json:"rangeLimitTtl,omitempty" tstype:"Duration"`
	MinPeerQuorum   int      `yaml:"minPeerQuorum,omitempty" json:"minPeerQuorum,omitempty"`
}

func (c *MeshHealthHintsPipelineConfig) IsEnabled() bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

func (c *MeshHealthHintsPipelineConfig) IsObserveOnly() bool {
	return c != nil && c.ObserveOnly != nil && *c.ObserveOnly
}

func (m *MeshConfig) SetDefaults(clusterKey string) error {
	if m == nil {
		return nil
	}
	if m.Listen == "" {
		m.Listen = "0.0.0.0:4090"
	}
	if m.Transport == nil {
		m.Transport = &MeshTransportConfig{}
	}
	if m.Transport.Driver == "" {
		m.Transport.Driver = "direct"
	}
	m.Transport.Driver = strings.ToLower(strings.TrimSpace(m.Transport.Driver))

	if m.Transport.Driver == "direct" {
		if m.Transport.Direct == nil {
			m.Transport.Direct = &MeshDirectTransportConfig{}
		}
		d := m.Transport.Direct
		if d.RequestTimeout == 0 {
			d.RequestTimeout = Duration(5 * time.Millisecond)
		}
		if d.CrossRegionTimeout == 0 {
			d.CrossRegionTimeout = Duration(25 * time.Millisecond)
		}
		if d.PushTimeout == 0 {
			d.PushTimeout = Duration(200 * time.Millisecond)
		}
		if d.MaxPushBytes <= 0 {
			d.MaxPushBytes = 65536
		}
		if d.MaxStoreBytes <= 0 {
			d.MaxStoreBytes = 16 << 20
		}
		if d.DirectFanoutLimit <= 0 {
			d.DirectFanoutLimit = 20
		}
		if d.GossipFanout <= 0 {
			d.GossipFanout = 6
		}
		if d.CircuitBreakerThreshold <= 0 {
			d.CircuitBreakerThreshold = 3
		}
		if d.CircuitBreakerCooldown == 0 {
			d.CircuitBreakerCooldown = Duration(10 * time.Second)
		}
	} else if m.Transport.Driver == "redis" {
		if m.Transport.Redis == nil {
			m.Transport.Redis = &MeshRedisTransportConfig{}
		}
		if m.Transport.Redis.KeyPrefix == "" {
			if clusterKey != "" {
				m.Transport.Redis.KeyPrefix = clusterKey + ":mesh:v1"
			} else {
				m.Transport.Redis.KeyPrefix = "erpc:mesh:v1"
			}
		}
		if m.Transport.Redis.RequestTimeout == 0 {
			m.Transport.Redis.RequestTimeout = Duration(25 * time.Millisecond)
		}
		if m.Transport.Redis.Connector != nil {
			if err := m.Transport.Redis.Connector.SetDefaults(connectorScopeSharedState); err != nil {
				return err
			}
		}
	}

	if m.Discovery != nil {
		m.Discovery.Driver = strings.ToLower(strings.TrimSpace(m.Discovery.Driver))
		if m.Discovery.RefreshInterval == 0 {
			m.Discovery.RefreshInterval = Duration(5 * time.Second)
		}
		if m.Discovery.DNS != nil {
			if m.Discovery.DNS.RecordType == "" {
				m.Discovery.DNS.RecordType = "a"
			}
			if m.Discovery.DNS.Port <= 0 && strings.EqualFold(m.Discovery.DNS.RecordType, "a") {
				m.Discovery.DNS.Port = 4090
			}
		}
	}

	if m.Pipelines == nil {
		m.Pipelines = &MeshPipelinesConfig{}
	}
	if m.Pipelines.ChainTracker == nil {
		m.Pipelines.ChainTracker = &MeshChainTrackerPipelineConfig{}
	}
	if m.Pipelines.ChainTracker.Scope == "" {
		m.Pipelines.ChainTracker.Scope = "region"
	}
	if m.Pipelines.ChainTracker.ReceiptsTtl == 0 {
		m.Pipelines.ChainTracker.ReceiptsTtl = Duration(2 * time.Minute)
	}
	if m.Pipelines.StatePollers == nil {
		m.Pipelines.StatePollers = &MeshStatePollersPipelineConfig{}
	}
	if m.Pipelines.StatePollers.LeaseTtl == 0 {
		m.Pipelines.StatePollers.LeaseTtl = Duration(15 * time.Second)
	}
	if m.Pipelines.StatePollers.FallbackAfter == 0 {
		m.Pipelines.StatePollers.FallbackAfter = Duration(2 * time.Second)
	}
	if m.Pipelines.HealthHints == nil {
		m.Pipelines.HealthHints = &MeshHealthHintsPipelineConfig{}
	}
	if m.Pipelines.HealthHints.PublishInterval == 0 {
		m.Pipelines.HealthHints.PublishInterval = Duration(time.Second)
	}
	if m.Pipelines.HealthHints.CordonTtl == 0 {
		m.Pipelines.HealthHints.CordonTtl = Duration(30 * time.Second)
	}
	if m.Pipelines.HealthHints.RangeLimitTtl == 0 {
		m.Pipelines.HealthHints.RangeLimitTtl = Duration(5 * time.Minute)
	}
	if m.Pipelines.HealthHints.MinPeerQuorum <= 0 {
		m.Pipelines.HealthHints.MinPeerQuorum = 2
	}
	return nil
}

func (m *MeshConfig) Validate() error {
	if !m.IsEnabled() {
		return nil
	}
	if m.Transport == nil {
		return fmt.Errorf("mesh.transport is required when mesh is enabled")
	}
	switch m.Transport.Driver {
	case "direct":
		if m.Discovery != nil {
			switch m.Discovery.Driver {
			case "", "static":
			case "dns":
				if m.Discovery.DNS == nil || strings.TrimSpace(m.Discovery.DNS.Hostname) == "" {
					return fmt.Errorf("mesh.discovery.dns.hostname is required for dns discovery")
				}
			case "kubernetes":
				if m.Discovery.Kubernetes == nil || (strings.TrimSpace(m.Discovery.Kubernetes.Service) == "" && strings.TrimSpace(m.Discovery.Kubernetes.LabelSelector) == "") {
					return fmt.Errorf("mesh.discovery.kubernetes requires service or labelSelector")
				}
			default:
				return fmt.Errorf("mesh.discovery.driver must be 'static', 'dns', or 'kubernetes', got %q", m.Discovery.Driver)
			}
		}
	case "redis":
		if m.Transport.Redis == nil || m.Transport.Redis.Connector == nil {
			return fmt.Errorf("mesh.transport.redis.connector is required when mesh.transport.driver is 'redis'")
		}
		if err := m.Transport.Redis.Connector.Validate(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("mesh.transport.driver must be 'direct' or 'redis', got %q", m.Transport.Driver)
	}
	if m.Pipelines != nil && m.Pipelines.ChainTracker != nil {
		s := strings.ToLower(m.Pipelines.ChainTracker.Scope)
		if s != "" && s != "region" && s != "global" {
			return fmt.Errorf("mesh.pipelines.chainTracker.scope must be 'region' or 'global', got %q", m.Pipelines.ChainTracker.Scope)
		}
	}
	return nil
}
