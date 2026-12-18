package common

import (
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMaxResponseBytes_ConfigDefaultsAndValidation(t *testing.T) {
	t.Run("validation rejects negative network value", func(t *testing.T) {
		v := int64(-1)
		n := &NetworkConfig{Architecture: ArchitectureEvm, Evm: &EvmNetworkConfig{ChainId: 1}, MaxResponseBytes: &v}
		require.NoError(t, n.SetDefaults(nil, nil))
		err := n.Validate(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "network.*.maxResponseBytes must be 0 (no limit) or greater")
	})

	t.Run("validation rejects negative networkDefaults value", func(t *testing.T) {
		v := int64(-5)
		d := &NetworkDefaults{MaxResponseBytes: &v}
		err := d.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "networkDefaults.maxResponseBytes must be 0 (no limit) or greater")
	})

	t.Run("zero means unlimited", func(t *testing.T) {
		v := int64(0)
		n := &NetworkConfig{Architecture: ArchitectureEvm, Evm: &EvmNetworkConfig{ChainId: 1}, MaxResponseBytes: &v}
		require.NoError(t, n.SetDefaults(nil, nil))
		require.NoError(t, n.Validate(nil))
		assert.Equal(t, int64(0), n.MaxResponseBytesLimit())
	})

	t.Run("inherits from networkDefaults and respects per-network override", func(t *testing.T) {
		def := int64(50 * 1024 * 1024)
		override := int64(10 * 1024 * 1024)
		zero := int64(0)

		inherited := &NetworkConfig{Architecture: ArchitectureEvm}
		require.NoError(t, inherited.SetDefaults(nil, &NetworkDefaults{MaxResponseBytes: &def}))
		assert.Equal(t, def, inherited.MaxResponseBytesLimit())

		overridden := &NetworkConfig{Architecture: ArchitectureEvm, MaxResponseBytes: &override}
		require.NoError(t, overridden.SetDefaults(nil, &NetworkDefaults{MaxResponseBytes: &def}))
		assert.Equal(t, override, overridden.MaxResponseBytesLimit())

		disabled := &NetworkConfig{Architecture: ArchitectureEvm, MaxResponseBytes: &zero}
		require.NoError(t, disabled.SetDefaults(nil, &NetworkDefaults{MaxResponseBytes: &def}))
		assert.Equal(t, int64(0), disabled.MaxResponseBytesLimit())
	})
}

func TestErrEndpointResponseTooLarge_Semantics(t *testing.T) {
	err := NewErrEndpointResponseTooLarge(1024)
	require.True(t, HasErrorCode(err, ErrCodeEndpointResponseTooLarge))

	// Must not feed eth_getLogs splitting/merging or retry across upstreams.
	assert.False(t, HasErrorCode(err, ErrCodeEndpointRequestTooLarge))
	assert.False(t, IsRetryableTowardsUpstream(err))
	assert.False(t, IsRetryableTowardNetwork(err))
	assert.True(t, IsClientError(err))

	var typed *ErrEndpointResponseTooLarge
	require.ErrorAs(t, err, &typed)
	assert.Equal(t, http.StatusRequestEntityTooLarge, typed.ErrorStatusCode())

	jrpcErr := TranslateToJsonRpcException(err)
	require.NotNil(t, jrpcErr)
	assert.Contains(t, jrpcErr.Error(), "1024 bytes (maxResponseBytes)")

	var errsMap sync.Map
	errsMap.Store(NewFakeUpstream("u1"), err)
	ex := NewErrUpstreamsExhausted(nil, &errsMap, "proj", "evm:137", "eth_getLogs", 0, 1, 0, 0, 0)
	var exTyped *ErrUpstreamsExhausted
	require.ErrorAs(t, ex, &exTyped)
	summary := exTyped.SummarizeCauses()
	assert.Contains(t, summary, "too large")
	assert.NotContains(t, summary, "unknown errors")
}
