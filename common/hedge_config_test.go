package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestHedgePolicyConfig_SkipTagsAndNonAmplifyingFlags(t *testing.T) {
	t.Parallel()

	const src = `
delay: 200ms
maxCount: 1
skipTags:
  - "tier:expensive"
  - "billing:*"
skipOnRetry: true
stopOnFastFailure: true
`
	var h HedgePolicyConfig
	require.NoError(t, yaml.Unmarshal([]byte(src), &h))
	require.NoError(t, h.SetDefaults(nil))
	require.NoError(t, h.Validate())

	assert.Equal(t, []string{"tier:expensive", "billing:*"}, h.SkipTags)
	assert.True(t, h.SkipOnRetry)
	assert.True(t, h.StopOnFastFailure)

	// Copy deep-copies SkipTags.
	cp := h.Copy()
	cp.SkipTags[0] = "mutated"
	assert.Equal(t, "tier:expensive", h.SkipTags[0])

	// Defaults inheritance and explicit false / empty-slice overrides via YAML and JSON.
	defaults := &HedgePolicyConfig{
		Delay:             NewStaticDuration(150 * time.Millisecond),
		MaxCount:          1,
		SkipTags:          []string{"tier:expensive"},
		SkipOnRetry:       true,
		StopOnFastFailure: true,
	}

	var inherited HedgePolicyConfig
	require.NoError(t, yaml.Unmarshal([]byte("maxCount: 1\n"), &inherited))
	require.NoError(t, inherited.SetDefaults(defaults))
	assert.Equal(t, []string{"tier:expensive"}, inherited.SkipTags)
	assert.True(t, inherited.SkipOnRetry)
	assert.True(t, inherited.StopOnFastFailure)

	var overriddenYAML HedgePolicyConfig
	require.NoError(t, yaml.Unmarshal([]byte("maxCount: 1\nskipTags: []\nskipOnRetry: false\nstopOnFastFailure: false\n"), &overriddenYAML))
	require.NoError(t, overriddenYAML.SetDefaults(defaults))
	assert.Empty(t, overriddenYAML.SkipTags)
	assert.False(t, overriddenYAML.SkipOnRetry, "explicit skipOnRetry: false must override true default")
	assert.False(t, overriddenYAML.StopOnFastFailure, "explicit stopOnFastFailure: false must override true default")

	var overriddenJSON HedgePolicyConfig
	require.NoError(t, overriddenJSON.UnmarshalJSON([]byte(`{"maxCount":1,"skipTags":[],"skipOnRetry":false,"stopOnFastFailure":false}`)))
	require.NoError(t, overriddenJSON.SetDefaults(defaults))
	assert.Empty(t, overriddenJSON.SkipTags)
	assert.False(t, overriddenJSON.SkipOnRetry)
	assert.False(t, overriddenJSON.StopOnFastFailure)

	// Serialization round-trip (erpc dump -> reload -> SetDefaults) must preserve
	// explicit skipTags: [], skipOnRetry: false, and stopOnFastFailure: false overrides.
	dumpedYAML, err := yaml.Marshal(overriddenYAML)
	require.NoError(t, err)
	var reloadedYAML HedgePolicyConfig
	require.NoError(t, yaml.Unmarshal(dumpedYAML, &reloadedYAML))
	require.NoError(t, reloadedYAML.SetDefaults(defaults))
	assert.NotNil(t, reloadedYAML.SkipTags)
	assert.Empty(t, reloadedYAML.SkipTags, "YAML dump/reload must preserve explicit empty skipTags: []")
	assert.False(t, reloadedYAML.SkipOnRetry, "YAML dump/reload must preserve explicit skipOnRetry: false")
	assert.False(t, reloadedYAML.StopOnFastFailure, "YAML dump/reload must preserve explicit stopOnFastFailure: false")

	dumpedJSON, err := SonicCfg.Marshal(overriddenJSON)
	require.NoError(t, err)
	var reloadedJSON HedgePolicyConfig
	require.NoError(t, SonicCfg.Unmarshal(dumpedJSON, &reloadedJSON))
	require.NoError(t, reloadedJSON.SetDefaults(defaults))
	assert.NotNil(t, reloadedJSON.SkipTags)
	assert.Empty(t, reloadedJSON.SkipTags, "JSON dump/reload must preserve explicit empty skipTags: []")
	assert.False(t, reloadedJSON.SkipOnRetry, "JSON dump/reload must preserve explicit skipOnRetry: false")
	assert.False(t, reloadedJSON.StopOnFastFailure, "JSON dump/reload must preserve explicit stopOnFastFailure: false")

	// Blank skipTags entries must fail Validate().
	bad := &HedgePolicyConfig{
		Delay:    NewStaticDuration(100 * time.Millisecond),
		MaxCount: 1,
		SkipTags: []string{"tier:expensive", "   "},
	}
	err = bad.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "skipTags[1]")
}
