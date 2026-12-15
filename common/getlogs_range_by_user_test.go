package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEvmNetworkConfig_GetLogsMaxAllowedRangeByUser_DefaultsAndValidation(t *testing.T) {
	t.Run("inherits and merges per-user overrides from networkDefaults", func(t *testing.T) {
		defaults := &NetworkDefaults{
			Evm: &EvmNetworkConfig{
				GetLogsMaxAllowedRange: 20_000,
				GetLogsMaxAllowedRangeByUser: map[string]int64{
					"public_*": 2_000,
					"vip_user": 50_000,
				},
			},
		}

		// Network overrides one entry and keeps the inherited entry.
		netOverride := &NetworkConfig{
			Architecture: ArchitectureEvm,
			Evm: &EvmNetworkConfig{
				ChainId: 123,
				GetLogsMaxAllowedRangeByUser: map[string]int64{
					"public_*": 1_000,
				},
			},
		}
		require.NoError(t, netOverride.SetDefaults(nil, defaults))
		assert.Equal(t, int64(20_000), netOverride.Evm.GetLogsMaxAllowedRange)
		assert.Equal(t, map[string]int64{
			"public_*": 1_000,
			"vip_user": 50_000,
		}, netOverride.Evm.GetLogsMaxAllowedRangeByUser)

		// Network with nil Evm clones the map instead of aliasing defaults.
		netNilEvm := &NetworkConfig{Architecture: ArchitectureEvm}
		require.NoError(t, netNilEvm.SetDefaults(nil, defaults))
		assert.Equal(t, map[string]int64{
			"public_*": 2_000,
			"vip_user": 50_000,
		}, netNilEvm.Evm.GetLogsMaxAllowedRangeByUser)
		netNilEvm.Evm.GetLogsMaxAllowedRangeByUser["public_*"] = 999
		assert.Equal(t, int64(2_000), defaults.Evm.GetLogsMaxAllowedRangeByUser["public_*"])
	})

	t.Run("validation rejects non-positive limits and empty patterns", func(t *testing.T) {
		base := func(byUser map[string]int64) *EvmNetworkConfig {
			return &EvmNetworkConfig{
				ChainId:                      123,
				FallbackFinalityDepth:        10,
				GetLogsMaxAllowedRange:       20_000,
				GetLogsMaxAllowedRangeByUser: byUser,
			}
		}

		assert.NoError(t, base(map[string]int64{"public_key": 2_000, "free_*": 500}).Validate())

		err := base(map[string]int64{"public_key": 0}).Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")

		err = base(map[string]int64{"public_key": -5}).Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")

		err = base(map[string]int64{"": 2_000}).Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid pattern")
	})
}
