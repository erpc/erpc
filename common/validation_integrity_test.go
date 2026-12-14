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

	t.Run("nullTxLookup minConfirmations validates and caches parsed int", func(t *testing.T) {
		RegisterIntegrityCheckID("nullTxLookup")
		for _, tc := range []struct {
			raw  string
			want int
		}{
			{"0", 0},
			{"1", 1},
			{"2", 2},
			{" 3 ", 3},
		} {
			oc := &IntegrityCheckConfig{Params: map[string]string{"minConfirmations": tc.raw}}
			c := &IntegrityConfig{IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{"nullTxLookup": oc},
			}}
			require.NoError(t, c.Validate(), "raw=%q", tc.raw)
			// Verify Copy preserves the pre-parsed value and hot-path read does not re-parse Params.
			cp := oc.Copy()
			oc.Params = nil
			cp.Params = nil
			assert.Equal(t, tc.want, oc.NullTxMinConfirmations(), "raw=%q", tc.raw)
			assert.Equal(t, tc.want, cp.NullTxMinConfirmations(), "copied raw=%q", tc.raw)
		}
	})

	t.Run("nullTxLookup invalid minConfirmations rejected", func(t *testing.T) {
		RegisterIntegrityCheckID("nullTxLookup")
		for _, bad := range []string{"-1", "two", "2.0", "", "   "} {
			c := &IntegrityConfig{IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"nullTxLookup": {Params: map[string]string{"minConfirmations": bad}},
				},
			}}
			err := c.Validate()
			require.Error(t, err, "bad=%q", bad)
			assert.Contains(t, err.Error(), "minConfirmations", "bad=%q", bad)
		}
	})

	t.Run("nullTxLookup invalid minConfirmations inside profile rejected", func(t *testing.T) {
		RegisterIntegrityCheckID("nullTxLookup")
		c := &IntegrityConfig{
			Profiles: map[string]*IntegritySettings{
				"fast": {
					Checks: map[string]*IntegrityCheckConfig{
						"nullTxLookup": {Params: map[string]string{"minConfirmations": "-2"}},
					},
				},
			},
		}
		err := c.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "profiles.fast")
		assert.Contains(t, err.Error(), "minConfirmations")
	})
}
