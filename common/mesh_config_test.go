package common

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestMeshConfig_DefaultsAndValidation(t *testing.T) {
	t.Run("disabled mesh skips validation", func(t *testing.T) {
		cfg := &MeshConfig{}
		require.NoError(t, cfg.SetDefaults("cluster-a"))
		require.NoError(t, cfg.Validate())
		require.False(t, cfg.IsEnabled())
	})

	t.Run("direct dns config parses and validates", func(t *testing.T) {
		raw := `
enabled: true
region: us-east-1
zone: us-east-1a
discovery:
  driver: dns
  dns:
    hostname: erpc-headless.default.svc.cluster.local
transport:
  driver: direct
`
		var cfg MeshConfig
		require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
		require.NoError(t, cfg.SetDefaults("my-cluster"))
		require.NoError(t, cfg.Validate())

		require.True(t, cfg.IsEnabled())
		require.Equal(t, "0.0.0.0:4090", cfg.Listen)
		require.Equal(t, 4090, cfg.Discovery.DNS.Port)
		require.Equal(t, "a", cfg.Discovery.DNS.RecordType)
		require.Equal(t, 5*time.Millisecond, cfg.Transport.Direct.RequestTimeout.Duration())
		require.Equal(t, 25*time.Millisecond, cfg.Transport.Direct.CrossRegionTimeout.Duration())
		require.Equal(t, 20, cfg.Transport.Direct.DirectFanoutLimit)
		require.Equal(t, 6, cfg.Transport.Direct.GossipFanout)
		require.Equal(t, 65536, cfg.Transport.Direct.MaxPushBytes)
		require.True(t, cfg.Pipelines.ChainTracker.IsEnabled())
		require.False(t, cfg.Pipelines.ChainTracker.IsObserveOnly())
		require.True(t, cfg.Pipelines.ChainTracker.ServesHeldAnswers())
		require.True(t, cfg.Pipelines.StatePollers.EvmFinalizedEnabled())
		require.False(t, cfg.Pipelines.StatePollers.IsObserveOnly())
		require.True(t, cfg.Pipelines.StatePollers.SvmSlotsEnabled())
		require.True(t, cfg.Pipelines.HealthHints.IsEnabled())
		require.False(t, cfg.Pipelines.HealthHints.IsObserveOnly())
		require.Equal(t, 2, cfg.Pipelines.HealthHints.MinPeerQuorum)
	})

	t.Run("pipeline observeOnly shadow mode parses cleanly", func(t *testing.T) {
		raw := `
enabled: true
discovery:
  driver: static
  static:
    peers:
      - addr: "127.0.0.1:4091"
pipelines:
  chainTracker:
    observeOnly: true
  statePollers:
    observeOnly: true
  healthHints:
    observeOnly: true
`
		var cfg MeshConfig
		require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
		require.NoError(t, cfg.SetDefaults("shadow-cluster"))
		require.NoError(t, cfg.Validate())
		require.True(t, cfg.Pipelines.ChainTracker.IsObserveOnly())
		require.True(t, cfg.Pipelines.StatePollers.IsObserveOnly())
		require.True(t, cfg.Pipelines.HealthHints.IsObserveOnly())

		hm := &HeadMeshConfig{ObserveOnly: cfg.Pipelines.StatePollers.ObserveOnly}
		require.True(t, hm.IsObserveOnly())
		require.True(t, hm.IsEvmFinalizedObserveOnly())
		require.True(t, hm.IsSvmSlotsObserveOnly())
		require.False(t, (*HeadMeshConfig)(nil).IsObserveOnly())
		require.False(t, (*HeadMeshConfig)(nil).IsEvmFinalizedObserveOnly())
		require.False(t, (*HeadMeshConfig)(nil).IsSvmSlotsObserveOnly())
	})

	t.Run("per-feature finalized and SVM observeOnly overrides active evmLatest", func(t *testing.T) {
		raw := `
enabled: true
discovery:
  driver: static
  static:
    peers:
      - addr: "127.0.0.1:4091"
pipelines:
  statePollers:
    enabled: true
    observeOnly: false
    evmLatest: true
    evmFinalized: true
    evmFinalizedObserveOnly: true
    svmSlots: true
    svmSlotsObserveOnly: true
    demandHeartbeats: false
`
		var cfg MeshConfig
		require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
		require.NoError(t, cfg.SetDefaults("stage3-shadow"))
		require.NoError(t, cfg.Validate())
		require.False(t, cfg.Pipelines.StatePollers.IsObserveOnly())
		require.True(t, cfg.Pipelines.StatePollers.IsEvmFinalizedObserveOnly())
		require.True(t, cfg.Pipelines.StatePollers.IsSvmSlotsObserveOnly())
		require.False(t, cfg.Pipelines.StatePollers.DemandHeartbeatsEnabled())

		hm := &HeadMeshConfig{
			ObserveOnly:             cfg.Pipelines.StatePollers.ObserveOnly,
			EvmFinalizedObserveOnly: cfg.Pipelines.StatePollers.EvmFinalizedObserveOnly,
			SvmSlotsObserveOnly:     cfg.Pipelines.StatePollers.SvmSlotsObserveOnly,
		}
		require.False(t, hm.IsObserveOnly())
		require.True(t, hm.IsEvmFinalizedObserveOnly())
		require.True(t, hm.IsSvmSlotsObserveOnly())
	})

	t.Run("mesh auth token is redacted in JSON and YAML output", func(t *testing.T) {
		raw := `
enabled: true
auth:
  token: "super-secret-mesh-token-123"
discovery:
  driver: static
  static:
    peers:
      - addr: "127.0.0.1:4091"
`
		var cfg MeshConfig
		require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
		require.Equal(t, "super-secret-mesh-token-123", cfg.Auth.Token)

		jBytes, err := json.Marshal(&cfg)
		require.NoError(t, err)
		require.NotContains(t, string(jBytes), "super-secret-mesh-token-123")
		require.Contains(t, string(jBytes), "REDACTED")

		yBytes, err := yaml.Marshal(&cfg)
		require.NoError(t, err)
		require.NotContains(t, string(yBytes), "super-secret-mesh-token-123")
		require.Contains(t, string(yBytes), "REDACTED")
	})

	t.Run("kubernetes discovery validates service or labelSelector", func(t *testing.T) {
		enabled := true
		cfg := &MeshConfig{
			Enabled: &enabled,
			Discovery: &MeshDiscoveryConfig{
				Driver:     "kubernetes",
				Kubernetes: &MeshKubernetesDiscovery{},
			},
		}
		require.NoError(t, cfg.SetDefaults("k8s"))
		require.Error(t, cfg.Validate())

		cfg.Discovery.Kubernetes.Service = "erpc-headless"
		require.NoError(t, cfg.Validate())
	})

	t.Run("redis transport requires connector", func(t *testing.T) {
		enabled := true
		cfg := &MeshConfig{
			Enabled: &enabled,
			Transport: &MeshTransportConfig{
				Driver: "redis",
			},
		}
		require.NoError(t, cfg.SetDefaults("redis-cluster"))
		require.Error(t, cfg.Validate())
	})

	t.Run("invalid chainTracker scope fails", func(t *testing.T) {
		enabled := true
		cfg := &MeshConfig{
			Enabled: &enabled,
			Pipelines: &MeshPipelinesConfig{
				ChainTracker: &MeshChainTrackerPipelineConfig{Scope: "planet"},
			},
		}
		require.NoError(t, cfg.SetDefaults("c"))
		require.Error(t, cfg.Validate())
	})
}
