package common

import (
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
		require.True(t, cfg.Pipelines.ChainTracker.IsEnabled())
		require.True(t, cfg.Pipelines.ChainTracker.ServesHeldAnswers())
		require.True(t, cfg.Pipelines.StatePollers.EvmFinalizedEnabled())
		require.True(t, cfg.Pipelines.StatePollers.SvmSlotsEnabled())
		require.True(t, cfg.Pipelines.HealthHints.IsEnabled())
		require.Equal(t, 2, cfg.Pipelines.HealthHints.MinPeerQuorum)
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
