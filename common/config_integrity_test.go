package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestIntegrityConfig_YAMLInlineRoundTrip(t *testing.T) {
	src := `
level: corroborated
headerMode: profiles
trustUnverifiedEmptyBlockHeaders: true
budget:
  maxPerSecond: 50
  maxConcurrent: 8
invalidBehavior:
  finalized: hardReject
  unfinalized: recordOnly
checks:
  receiptVsBlock:
    enabled: true
    onFailure: hardReject
  bloomMatch:
    params:
      mode: superset
profiles:
  strict:
    level: authoritative
    invalidBehavior:
      finalized: hardReject
      unfinalized: hardReject
`
	var cfg IntegrityConfig
	require.NoError(t, yaml.Unmarshal([]byte(src), &cfg))

	// Inline IntegritySettings fields must hoist to the top level.
	assert.Equal(t, "corroborated", cfg.Level)
	assert.Equal(t, "profiles", cfg.HeaderMode)
	require.NotNil(t, cfg.TrustUnverifiedEmptyBlockHeaders)
	assert.True(t, *cfg.TrustUnverifiedEmptyBlockHeaders)

	require.NotNil(t, cfg.Budget)
	assert.Equal(t, 50, cfg.Budget.MaxPerSecond)
	assert.Equal(t, 8, cfg.Budget.MaxConcurrent)

	require.NotNil(t, cfg.InvalidBehavior)
	assert.Equal(t, "hardReject", cfg.InvalidBehavior.Finalized)
	assert.Equal(t, "recordOnly", cfg.InvalidBehavior.Unfinalized)

	require.Contains(t, cfg.Checks, "receiptVsBlock")
	require.NotNil(t, cfg.Checks["receiptVsBlock"].Enabled)
	assert.True(t, *cfg.Checks["receiptVsBlock"].Enabled)
	assert.Equal(t, "hardReject", cfg.Checks["receiptVsBlock"].OnFailure)
	assert.Equal(t, "superset", cfg.Checks["bloomMatch"].Params["mode"])

	require.Contains(t, cfg.Profiles, "strict")
	assert.Equal(t, "authoritative", cfg.Profiles["strict"].Level)
	require.NotNil(t, cfg.Profiles["strict"].InvalidBehavior)
	assert.Equal(t, "hardReject", cfg.Profiles["strict"].InvalidBehavior.Unfinalized)
}

func TestMergeIntegrityConfig(t *testing.T) {
	tru, fls := true, false
	project := &IntegrityConfig{
		IntegritySettings:                IntegritySettings{Level: "corroborated", Budget: &IntegrityBudgetConfig{MaxPerSecond: 10}},
		HeaderMode:                       "off",
		TrustUnverifiedEmptyBlockHeaders: &tru,
		Profiles:                         map[string]*IntegritySettings{"a": {Level: "intrinsic"}},
	}
	network := &IntegrityConfig{
		IntegritySettings: IntegritySettings{Level: "authoritative"}, // overrides level only
		Profiles:          map[string]*IntegritySettings{"b": {Level: "off"}},
	}

	t.Run("nil base returns over", func(t *testing.T) {
		assert.Equal(t, "authoritative", MergeIntegrityConfig(nil, network).Level)
	})
	t.Run("nil over returns base", func(t *testing.T) {
		assert.Equal(t, "corroborated", MergeIntegrityConfig(project, nil).Level)
	})
	t.Run("network overrides project; unspecified fields inherited", func(t *testing.T) {
		m := MergeIntegrityConfig(project, network)
		assert.Equal(t, "authoritative", m.Level) // network wins
		require.NotNil(t, m.Budget)
		assert.Equal(t, 10, m.Budget.MaxPerSecond) // inherited from project
		assert.Equal(t, "off", m.HeaderMode)       // inherited (network unset)
		require.NotNil(t, m.TrustUnverifiedEmptyBlockHeaders)
		assert.True(t, *m.TrustUnverifiedEmptyBlockHeaders) // inherited from project
		assert.Contains(t, m.Profiles, "a")                 // project profile kept
		assert.Contains(t, m.Profiles, "b")                 // network profile added
	})
	t.Run("network overrides trustUnverifiedEmptyBlockHeaders without aliasing", func(t *testing.T) {
		over := &IntegrityConfig{TrustUnverifiedEmptyBlockHeaders: &fls}
		m := MergeIntegrityConfig(project, over)
		require.NotNil(t, m.TrustUnverifiedEmptyBlockHeaders)
		assert.False(t, *m.TrustUnverifiedEmptyBlockHeaders)
		*m.TrustUnverifiedEmptyBlockHeaders = true
		assert.False(t, *over.TrustUnverifiedEmptyBlockHeaders)
	})
	t.Run("result is a deep copy of inputs", func(t *testing.T) {
		m := MergeIntegrityConfig(project, network)
		m.Budget.MaxPerSecond = 999
		assert.Equal(t, 10, project.Budget.MaxPerSecond)
	})
	t.Run("overlapping check configs merge field-by-field instead of clobbering", func(t *testing.T) {
		// Case 1: project enables check; network adds params without repeating enabled: true.
		projEnable := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Enabled: &tru, OnFailure: "recordOnly"},
				},
			},
		}
		netParamsOnly := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Params: map[string]string{"deprioritizeTags": "tier:expensive"}},
				},
			},
		}
		m1 := MergeIntegrityConfig(projEnable, netParamsOnly)
		require.NotNil(t, m1.Checks["getLogsEmptyGate"].Enabled)
		assert.True(t, *m1.Checks["getLogsEmptyGate"].Enabled, "network params-only override must keep project enabled=true")
		assert.Equal(t, "recordOnly", m1.Checks["getLogsEmptyGate"].OnFailure)
		assert.Equal(t, "tier:expensive", m1.Checks["getLogsEmptyGate"].Params["deprioritizeTags"])

		// Case 2: project sets params; network repeats enabled: true without repeating params.
		projWithParams := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Enabled: &tru, Params: map[string]string{"deprioritizeTags": "tier:expensive"}},
				},
			},
		}
		netEnableOnly := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Enabled: &tru},
				},
			},
		}
		m2 := MergeIntegrityConfig(projWithParams, netEnableOnly)
		require.NotNil(t, m2.Checks["getLogsEmptyGate"].Enabled)
		assert.True(t, *m2.Checks["getLogsEmptyGate"].Enabled)
		assert.Equal(t, "tier:expensive", m2.Checks["getLogsEmptyGate"].Params["deprioritizeTags"], "network enabled-only override must keep inherited params")

		// Case 3: network explicitly clears deprioritizeTags with "" while keeping enabled: true.
		netClearParam := &IntegrityConfig{
			IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{
					"getLogsEmptyGate": {Params: map[string]string{"deprioritizeTags": ""}},
				},
			},
		}
		m3 := MergeIntegrityConfig(projWithParams, netClearParam)
		require.NotNil(t, m3.Checks["getLogsEmptyGate"].Enabled)
		assert.True(t, *m3.Checks["getLogsEmptyGate"].Enabled)
		assert.Equal(t, "", m3.Checks["getLogsEmptyGate"].Params["deprioritizeTags"])
	})
}

func TestIntegrityConfig_CopyIsDeep(t *testing.T) {
	tru := true
	orig := &IntegrityConfig{
		IntegritySettings: IntegritySettings{
			Level:           "authoritative",
			Checks:          map[string]*IntegrityCheckConfig{"x": {Enabled: &tru, Params: map[string]string{"a": "b"}}},
			Budget:          &IntegrityBudgetConfig{MaxPerSecond: 10},
			InvalidBehavior: &IntegrityInvalidBehaviorConfig{Finalized: "hardReject", Unfinalized: "recordOnly"},
		},
		HeaderMode:                       "full",
		TrustUnverifiedEmptyBlockHeaders: &tru,
		Profiles:                         map[string]*IntegritySettings{"p": {Level: "intrinsic"}},
	}
	cp := orig.Copy()

	// Mutate every nested field of the original; the copy must be unaffected.
	orig.Level = "off"
	*orig.TrustUnverifiedEmptyBlockHeaders = false
	*orig.Checks["x"].Enabled = false
	orig.Checks["x"].Params["a"] = "z"
	orig.Budget.MaxPerSecond = 0
	orig.InvalidBehavior.Finalized = "off"
	orig.Profiles["p"].Level = "off"

	assert.Equal(t, "authoritative", cp.Level)
	assert.Equal(t, "full", cp.HeaderMode)
	require.NotNil(t, cp.TrustUnverifiedEmptyBlockHeaders)
	assert.True(t, *cp.TrustUnverifiedEmptyBlockHeaders)
	assert.True(t, *cp.Checks["x"].Enabled)
	assert.Equal(t, "b", cp.Checks["x"].Params["a"])
	assert.Equal(t, 10, cp.Budget.MaxPerSecond)
	assert.Equal(t, "hardReject", cp.InvalidBehavior.Finalized)
	assert.Equal(t, "intrinsic", cp.Profiles["p"].Level)
}

func TestMigrateLegacyIntegrityChecks(t *testing.T) {
	tru := true
	t.Run("deprecated directive-default flags become integrity checks", func(t *testing.T) {
		n := &NetworkConfig{
			Architecture:      "evm",
			DirectiveDefaults: &DirectiveDefaultsConfig{DeprecatedValidateLogsBloomMatch: &tru, DeprecatedEnforceLogIndexStrictIncrements: &tru},
		}
		migrateLegacyIntegrityChecks(n)
		require.NotNil(t, n.Integrity)
		require.Contains(t, n.Integrity.Checks, "bloomMatch")
		require.NotNil(t, n.Integrity.Checks["bloomMatch"].Enabled)
		assert.True(t, *n.Integrity.Checks["bloomMatch"].Enabled)
		assert.Contains(t, n.Integrity.Checks, "logIndexContiguity")
	})

	t.Run("explicit integrity config wins over the legacy flag", func(t *testing.T) {
		fls := false
		n := &NetworkConfig{
			DirectiveDefaults: &DirectiveDefaultsConfig{DeprecatedValidateLogsBloomMatch: &tru},
			Integrity: &IntegrityConfig{IntegritySettings: IntegritySettings{
				Checks: map[string]*IntegrityCheckConfig{"bloomMatch": {Enabled: &fls}},
			}},
		}
		migrateLegacyIntegrityChecks(n)
		assert.False(t, *n.Integrity.Checks["bloomMatch"].Enabled, "user's explicit check must win")
	})

	t.Run("no legacy flags → no integrity config created", func(t *testing.T) {
		n := &NetworkConfig{DirectiveDefaults: &DirectiveDefaultsConfig{}}
		migrateLegacyIntegrityChecks(n)
		assert.Nil(t, n.Integrity)
	})

	t.Run("SetDefaults does not enable any data-integrity check (opt-in)", func(t *testing.T) {
		dd := &DirectiveDefaultsConfig{}
		require.NoError(t, dd.SetDefaults())
		assert.Nil(t, dd.DeprecatedValidateTransactionsRoot, "deprecated validation flags must not be defaulted on")
		n := &NetworkConfig{DirectiveDefaults: dd}
		migrateLegacyIntegrityChecks(n)
		assert.Nil(t, n.Integrity, "a defaulted network must run no integrity checks")
	})
}
