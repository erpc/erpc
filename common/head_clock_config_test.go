package common

import (
	"testing"
	"time"

	"github.com/erpc/erpc/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestHeadClockConfig_DefaultsCopyAndValidation(t *testing.T) {
	t.Run("YAML unmarshal and zero defaults", func(t *testing.T) {
		var netCfg EvmNetworkConfig
		require.NoError(t, yaml.Unmarshal([]byte("chainId: 1\nheadClockMinInterval: 5s\n"), &netCfg))
		assert.Equal(t, 5*time.Second, netCfg.HeadClockMinInterval.Duration())

		var upCfg EvmUpstreamConfig
		require.NoError(t, yaml.Unmarshal([]byte("chainId: 1\nstrictStatePollerInterval: true\n"), &upCfg))
		assert.True(t, upCfg.StatePollerIntervalStrict())

		var emptyUp EvmUpstreamConfig
		assert.False(t, emptyUp.StatePollerIntervalStrict())
		assert.False(t, (*EvmUpstreamConfig)(nil).StatePollerIntervalStrict())
	})

	t.Run("networkDefaults.evm.headClockMinInterval propagates unless overridden", func(t *testing.T) {
		defaults := &NetworkDefaults{
			Evm: &EvmNetworkConfig{HeadClockMinInterval: Duration(10 * time.Second)},
		}
		nInherit := &NetworkConfig{
			Architecture: ArchitectureEvm,
			Evm:          &EvmNetworkConfig{ChainId: 1},
		}
		require.NoError(t, nInherit.SetDefaults(nil, defaults))
		assert.Equal(t, 10*time.Second, nInherit.Evm.HeadClockMinInterval.Duration())

		nOverride := &NetworkConfig{
			Architecture: ArchitectureEvm,
			Evm:          &EvmNetworkConfig{ChainId: 1, HeadClockMinInterval: Duration(3 * time.Second)},
		}
		require.NoError(t, nOverride.SetDefaults(nil, defaults))
		assert.Equal(t, 3*time.Second, nOverride.Evm.HeadClockMinInterval.Duration())
	})

	t.Run("upstreamDefaults.evm.strictStatePollerInterval propagates and deep-copies", func(t *testing.T) {
		defaults := &UpstreamConfig{
			Evm: &EvmUpstreamConfig{StrictStatePollerInterval: util.BoolPtr(true)},
		}

		// Upstream with nil Evm inherits via ApplyDefaults -> SetDefaults.
		uNilEvm := &UpstreamConfig{Id: "u1", Type: UpstreamTypeEvm, Endpoint: "http://example.com"}
		require.NoError(t, uNilEvm.ApplyDefaults(defaults))
		require.NotNil(t, uNilEvm.Evm)
		assert.True(t, uNilEvm.Evm.StatePollerIntervalStrict())

		// Upstream with non-nil Evm and nil StrictStatePollerInterval inherits a copy.
		uPartial := &UpstreamConfig{
			Id: "u2", Type: UpstreamTypeEvm, Endpoint: "http://example.com",
			Evm: &EvmUpstreamConfig{ChainId: 1},
		}
		require.NoError(t, uPartial.ApplyDefaults(defaults))
		assert.True(t, uPartial.Evm.StatePollerIntervalStrict())
		*uPartial.Evm.StrictStatePollerInterval = false
		assert.True(t, defaults.Evm.StatePollerIntervalStrict(), "mutating child must not mutate defaults")

		// Upstream that explicitly sets false overrides defaults=true.
		uFalse := &UpstreamConfig{
			Id: "u3", Type: UpstreamTypeEvm, Endpoint: "http://example.com",
			Evm: &EvmUpstreamConfig{ChainId: 1, StrictStatePollerInterval: util.BoolPtr(false)},
		}
		require.NoError(t, uFalse.ApplyDefaults(defaults))
		require.NoError(t, uFalse.SetDefaults(defaults))
		assert.False(t, uFalse.Evm.StatePollerIntervalStrict())

		// EvmUpstreamConfig.Copy deep-copies StrictStatePollerInterval.
		src := &EvmUpstreamConfig{ChainId: 1, StrictStatePollerInterval: util.BoolPtr(true)}
		cp := src.Copy()
		require.NotNil(t, cp.StrictStatePollerInterval)
		*cp.StrictStatePollerInterval = false
		assert.True(t, src.StatePollerIntervalStrict())
	})

	t.Run("negative headClockMinInterval fails validation", func(t *testing.T) {
		e := &EvmNetworkConfig{
			ChainId:                1,
			FallbackFinalityDepth:  10,
			GetLogsMaxAllowedRange: 1000,
			HeadClockMinInterval:   Duration(-time.Second),
		}
		require.Error(t, e.Validate())
		assert.Contains(t, e.Validate().Error(), "headClockMinInterval")

		nd := &NetworkDefaults{
			Evm: &EvmNetworkConfig{HeadClockMinInterval: Duration(-time.Second)},
		}
		require.Error(t, nd.Validate())
		assert.Contains(t, nd.Validate().Error(), "headClockMinInterval")
	})
}
