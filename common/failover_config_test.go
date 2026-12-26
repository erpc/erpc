package common

import (
	"testing"

	"github.com/erpc/erpc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestFailoverConfig_OnDemandFallbackHeads(t *testing.T) {
	t.Run("off unless set and failover not disabled", func(t *testing.T) {
		assert.False(t, (*FailoverConfig)(nil).FallbackHeadsOnDemand())
		assert.False(t, (&FailoverConfig{}).FallbackHeadsOnDemand())
		assert.False(t, (&FailoverConfig{OnDefaultsExhausted: util.BoolPtr(true)}).FallbackHeadsOnDemand())
		assert.True(t, (&FailoverConfig{OnDemandFallbackHeads: util.BoolPtr(true)}).FallbackHeadsOnDemand())
		assert.True(t, (&FailoverConfig{OnDefaultsExhausted: util.BoolPtr(true), OnDemandFallbackHeads: util.BoolPtr(true)}).FallbackHeadsOnDemand())
		assert.False(t, (&FailoverConfig{OnDefaultsExhausted: util.BoolPtr(false), OnDemandFallbackHeads: util.BoolPtr(true)}).FallbackHeadsOnDemand())
	})

	t.Run("refused with onDefaultsExhausted: false", func(t *testing.T) {
		for _, f := range []*FailoverConfig{
			nil,
			{OnDemandFallbackHeads: util.BoolPtr(false)},
			{OnDemandFallbackHeads: util.BoolPtr(true)},
			{OnDefaultsExhausted: util.BoolPtr(false), OnDemandFallbackHeads: util.BoolPtr(false)},
		} {
			require.NoError(t, f.Validate("network.*.failover"))
		}
		off := func() *FailoverConfig {
			return &FailoverConfig{OnDefaultsExhausted: util.BoolPtr(false), OnDemandFallbackHeads: util.BoolPtr(true)}
		}
		err := off().Validate("network.*.failover")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "network.*.failover.onDemandFallbackHeads cannot be combined with network.*.failover.onDefaultsExhausted: false")

		network := func(f *FailoverConfig) *NetworkConfig {
			n := &NetworkConfig{Architecture: ArchitectureEvm, Evm: &EvmNetworkConfig{ChainId: 1}, Failover: f}
			require.NoError(t, n.SetDefaults(nil, &NetworkDefaults{}))
			return n
		}
		require.ErrorContains(t, network(off()).Validate(&Config{}), "network.*.failover.onDemandFallbackHeads cannot be combined")
		require.ErrorContains(t, (&NetworkDefaults{Failover: off()}).Validate(), "networkDefaults.failover.onDemandFallbackHeads cannot be combined")
		require.NoError(t, network(&FailoverConfig{OnDemandFallbackHeads: util.BoolPtr(true)}).Validate(&Config{}))
		require.NoError(t, (&NetworkDefaults{Failover: &FailoverConfig{OnDemandFallbackHeads: util.BoolPtr(true)}}).Validate())
	})

	t.Run("parsed and inherited from networkDefaults", func(t *testing.T) {
		var d NetworkDefaults
		require.NoError(t, yaml.Unmarshal([]byte("failover:\n  onDemandFallbackHeads: true\n"), &d))
		n := &NetworkConfig{Architecture: ArchitectureEvm, Evm: &EvmNetworkConfig{ChainId: 1}}
		require.NoError(t, n.SetDefaults(nil, &d))
		require.True(t, n.Failover.FallbackHeadsOnDemand())
		// A deep copy: changing the network's never changes the defaults'.
		*n.Failover.OnDemandFallbackHeads = false
		assert.True(t, *d.Failover.OnDemandFallbackHeads)
	})
}
