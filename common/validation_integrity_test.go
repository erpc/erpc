package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every rule guards a silent runtime failure: an unknown level enables zero
// checks, an unknown check id does nothing, an unknown behavior keeps the
// default. Validation is the only place a typo is visible.

func TestIntegrityConfigValidate(t *testing.T) {
	// The check-id catalog is fed by the integrity package's init; common's
	// own tests don't link it, so register a couple of ids for the test.
	RegisterIntegrityCheckID("hashStability")
	RegisterIntegrityCheckID("receiptVsBlock")

	t.Run("nil config is valid", func(t *testing.T) {
		var c *IntegrityConfig
		assert.NoError(t, c.Validate())
	})

	t.Run("full valid config passes", func(t *testing.T) {
		c := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Level: "authoritative",
				Checks: map[string]*IntegrityCheckConfig{
					"receiptVsBlock": {Enabled: boolPtr(true), OnFailure: "recordOnly"},
				},
				InvalidBehavior: &IntegrityInvalidBehaviorConfig{Finalized: "hardReject", Unfinalized: "recordOnly"},
				Budget:          &IntegrityBudgetConfig{MaxPerSecond: 50, MaxConcurrent: 8},
			},
			HeaderMode: "profiles",
			Profiles:   map[string]*IntegritySettings{"strict": {Level: "authoritative"}},
		}
		assert.NoError(t, c.Validate())
	})

	t.Run("level is case-insensitive (runtime normalizes)", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{Level: "Intrinsic"}}
		assert.NoError(t, c.Validate())
	})

	t.Run("unknown level rejected", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{Level: "intrinsik"}}
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "integrity.level")
	})

	t.Run("unknown check id rejected with the known list", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{
			Checks: map[string]*IntegrityCheckConfig{"hashStabilty": {}},
		}}
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "hashStabilty")
		assert.Contains(t, err.Error(), "known ids")
	})

	t.Run("unknown onFailure rejected", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{
			Checks: map[string]*IntegrityCheckConfig{"hashStability": {OnFailure: "recordOnlyy"}},
		}}
		require.Error(t, c.Validate())
	})

	t.Run("unknown invalidBehavior rejected", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{
			InvalidBehavior: &IntegrityInvalidBehaviorConfig{Unfinalized: "rekect"},
		}}
		require.Error(t, c.Validate())
	})

	t.Run("unknown headerMode rejected", func(t *testing.T) {
		c := &IntegrityConfig{HeaderMode: "ful"}
		require.Error(t, c.Validate())
	})

	t.Run("bad profile settings rejected with the profile name", func(t *testing.T) {
		c := &IntegrityConfig{Profiles: map[string]*IntegritySettings{"lenient": {Level: "nope"}}}
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "profiles.lenient")
	})

	t.Run("negative budget rejected", func(t *testing.T) {
		c := &IntegrityConfig{IntegritySettings: IntegritySettings{
			Budget: &IntegrityBudgetConfig{MaxPerSecond: -1},
		}}
		require.Error(t, c.Validate())
	})

	t.Run("getLogsEmptyGate deprioritizeTags and trustTags params validated", func(t *testing.T) {
		RegisterIntegrityCheckID("getLogsEmptyGate")

		for _, valid := range []map[string]string{
			{"deprioritizeTags": "tier:expensive"},
			{"deprioritizeTags": "tier:expensive, tier:fallback"},
			{"deprioritizeTags": "tier:*"},
			{"deprioritizeTags": ""},
			{"deprioritizeTags": "   "},
			{"trustTags": "logs:atomic-with-head"},
			{"trustTags": "logs:atomic-with-head, tier:local"},
			{"trustTags": "logs:*"},
			{"trustTags": ""},
			{"trustTags": "   "},
			{"deprioritizeTags": "tier:expensive", "trustTags": "logs:atomic-with-head"},
		} {
			c := &IntegrityConfig{IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Enabled: boolPtr(true), Params: valid},
				},
			}}
			assert.NoError(t, c.Validate(), "params=%v", valid)
		}

		for _, invalid := range []struct {
			params  map[string]string
			wantSub string
		}{
			{map[string]string{"unknownParam": "tier:expensive"}, "supported params: deprioritizeTags, trustTags"},
			{map[string]string{"deprioritizeTags": ","}, "deprioritizeTags"},
			{map[string]string{"deprioritizeTags": "tier:expensive,"}, "deprioritizeTags"},
			{map[string]string{"deprioritizeTags": ",tier:expensive"}, "deprioritizeTags"},
			{map[string]string{"deprioritizeTags": "tier:expensive, ,tier:fallback"}, "deprioritizeTags"},
			{map[string]string{"deprioritizeTags": "tier:expensive tier:fallback"}, "deprioritizeTags"},
			{map[string]string{"trustTags": ","}, "trustTags"},
			{map[string]string{"trustTags": "logs:atomic-with-head,"}, "trustTags"},
			{map[string]string{"trustTags": ",logs:atomic-with-head"}, "trustTags"},
			{map[string]string{"trustTags": "logs:atomic-with-head, ,tier:local"}, "trustTags"},
			{map[string]string{"trustTags": "logs:atomic-with-head tier:local"}, "trustTags"},
		} {
			c := &IntegrityConfig{IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Enabled: boolPtr(true), Params: invalid.params},
				},
			}}
			err := c.Validate()
			require.Error(t, err, "params=%v", invalid.params)
			assert.Contains(t, err.Error(), invalid.wantSub)
		}
	})
}
