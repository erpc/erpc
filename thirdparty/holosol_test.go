package thirdparty

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHolosolVendor_SupportsNetwork(t *testing.T) {
	vendor := CreateHolosolVendor()
	ctx := context.Background()
	logger := zerolog.Nop()

	cases := []struct {
		networkId string
		expected  bool
	}{
		{"evm:1", true},
		{"evm:10", true},
		{"evm:56", true},
		{"evm:137", true},
		{"evm:143", true},
		{"evm:196", true},
		{"evm:999", true},
		{"evm:1329", true},
		{"evm:4663", true},
		{"evm:8453", true},
		{"evm:42161", true},
		{"evm:43114", true},
		{"evm:99901", true},
		{"evm:999999", false},
		{"solana:mainnet", false},
	}

	for _, c := range cases {
		t.Run(c.networkId, func(t *testing.T) {
			ok, err := vendor.SupportsNetwork(ctx, &logger, common.VendorSettings{}, c.networkId)
			assert.NoError(t, err)
			assert.Equal(t, c.expected, ok)
		})
	}
}

func TestHolosolVendor_Name(t *testing.T) {
	assert.Equal(t, "holosol", CreateHolosolVendor().Name())
}

func TestHolosolVendor_SupportsNetworkInvalidChain(t *testing.T) {
	svtCheckSupports(t, CreateHolosolVendor(), common.VendorSettings{}, []svtSupportCase{
		{"evm:abc", false, true},
	})
}

func TestHolosolVendor_GenerateConfigs(t *testing.T) {
	vendor := CreateHolosolVendor()
	ctx := context.Background()
	logger := zerolog.Nop()

	t.Run("session token builds plain /s/ url without extra headers", func(t *testing.T) {
		ups := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 8453}}
		cfgs, err := vendor.GenerateConfigs(ctx, &logger, ups, common.VendorSettings{"apiKey": "hs_test_session123"})
		require.NoError(t, err)
		require.Len(t, cfgs, 1)
		assert.Equal(t, "https://holosol.xyz/s/hs_test_session123/evm/base", cfgs[0].Endpoint)
		assert.Equal(t, common.UpstreamTypeEvm, cfgs[0].Type)
		assert.Equal(t, int64(500000), cfgs[0].Evm.GetLogsAutoSplittingRangeThreshold)
		assert.Empty(t, cfgs[0].JsonRpc.Headers)
	})

	t.Run("trial sentinel or empty key sets X-Holosol-Trial header", func(t *testing.T) {
		for _, settings := range []common.VendorSettings{{}, {"apiKey": "trial"}} {
			ups := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 1}}
			cfgs, err := vendor.GenerateConfigs(ctx, &logger, ups, settings)
			require.NoError(t, err)
			require.Len(t, cfgs, 1)
			assert.Equal(t, "https://holosol.xyz/evm/ethereum", cfgs[0].Endpoint)
			assert.Equal(t, "1", cfgs[0].JsonRpc.Headers["X-Holosol-Trial"])
		}
	})

	t.Run("non-hs api key sets Authorization Bearer header", func(t *testing.T) {
		ups := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 42161}}
		cfgs, err := vendor.GenerateConfigs(ctx, &logger, ups, common.VendorSettings{"apiKey": "hk_test_key"})
		require.NoError(t, err)
		require.Len(t, cfgs, 1)
		assert.Equal(t, "https://holosol.xyz/evm/arbitrum", cfgs[0].Endpoint)
		assert.Equal(t, "Bearer hk_test_key", cfgs[0].JsonRpc.Headers["Authorization"])
	})

	t.Run("inherited headers map is cloned before injecting credentials", func(t *testing.T) {
		inherited := map[string]string{"X-Caller": "keep"}
		bearerUps := &common.UpstreamConfig{
			Evm:     &common.EvmUpstreamConfig{ChainId: 42161},
			JsonRpc: &common.JsonRpcUpstreamConfig{Headers: inherited},
		}
		cfgs, err := vendor.GenerateConfigs(ctx, &logger, bearerUps, common.VendorSettings{"apiKey": "hk_test_key"})
		require.NoError(t, err)
		require.Len(t, cfgs, 1)
		assert.Equal(t, "Bearer hk_test_key", cfgs[0].JsonRpc.Headers["Authorization"])
		assert.Equal(t, map[string]string{"X-Caller": "keep"}, inherited, "inherited headers map must not be mutated")

		trialUps := &common.UpstreamConfig{
			Evm:     &common.EvmUpstreamConfig{ChainId: 1},
			JsonRpc: &common.JsonRpcUpstreamConfig{Headers: inherited},
		}
		cfgs, err = vendor.GenerateConfigs(ctx, &logger, trialUps, common.VendorSettings{})
		require.NoError(t, err)
		require.Len(t, cfgs, 1)
		assert.Equal(t, "1", cfgs[0].JsonRpc.Headers["X-Holosol-Trial"])
		assert.Equal(t, map[string]string{"X-Caller": "keep"}, inherited, "trial path must not mutate inherited headers map")
	})

	t.Run("sibling providers do not share injected credentials", func(t *testing.T) {
		shared := map[string]string{"X-Caller": "keep"}
		upsA := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 1}, JsonRpc: &common.JsonRpcUpstreamConfig{Headers: shared}}
		upsB := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 1}, JsonRpc: &common.JsonRpcUpstreamConfig{Headers: shared}}
		cfgsA, err := vendor.GenerateConfigs(ctx, &logger, upsA, common.VendorSettings{"apiKey": "hk_key_a"})
		require.NoError(t, err)
		cfgsB, err := vendor.GenerateConfigs(ctx, &logger, upsB, common.VendorSettings{"apiKey": "hk_key_b"})
		require.NoError(t, err)
		assert.Equal(t, "Bearer hk_key_a", cfgsA[0].JsonRpc.Headers["Authorization"])
		assert.Equal(t, "Bearer hk_key_b", cfgsB[0].JsonRpc.Headers["Authorization"])
		assert.Equal(t, map[string]string{"X-Caller": "keep"}, shared)
	})

	t.Run("unsupported chain returns empty", func(t *testing.T) {
		ups := &common.UpstreamConfig{Evm: &common.EvmUpstreamConfig{ChainId: 999999}}
		cfgs, err := vendor.GenerateConfigs(ctx, &logger, ups, common.VendorSettings{"apiKey": "hs_test_session123"})
		require.NoError(t, err)
		assert.Empty(t, cfgs)
	})

	t.Run("validation error branches", func(t *testing.T) {
		svtCheckGenErrors(t, CreateHolosolVendor, []svtErrCase{
			{"nil evm", &common.UpstreamConfig{}, common.VendorSettings{}, "holosol vendor requires upstream.evm to be defined"},
			{"zero chain", svtEvm(0), common.VendorSettings{}, "holosol vendor requires upstream.evm.chainId to be defined"},
		})
	})

	t.Run("preset endpoint passes through", func(t *testing.T) {
		cfg := svtCheckPreset(t, CreateHolosolVendor(), "https://holosol.xyz/evm/base")
		assert.Nil(t, cfg.JsonRpc.Headers)
	})
}

func TestHolosolVendor_GetVendorSpecificErrorIfAny(t *testing.T) {
	v := CreateHolosolVendor()

	t.Run("402 is a billing issue with x402 pointers", func(t *testing.T) {
		err, details := vendorErr(t, v, "eth_getLogs", 402, -32042, "credits exhausted", "d")
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointBillingIssue), "got %v", err)
		assert.Equal(t, common.JsonRpcErrorCapacityExceeded, normalizedCode(t, err))
		assert.Contains(t, err.Error(), "holosol x402 credits required")
		assert.Contains(t, err.Error(), "credits exhausted")
		for k, want := range map[string]interface{}{
			"data":               "d",
			"paymentManifestUrl": "https://holosol.xyz/.well-known/x402.json",
			"paymentClaimUrl":    "https://holosol.xyz/x402/claim",
			"pricingUrl":         "https://holosol.xyz/x402/pricing",
			"treasuryEvmAddress": "0x8A193833B5a78dB53E70e3a4a4f9bbb5975F3FC1",
		} {
			assert.Equal(t, want, details[k], k)
		}
	})

	t.Run("429 is capacity exceeded", func(t *testing.T) {
		err, _ := vendorErr(t, v, "eth_getLogs", 429, -32005, "rate limit", "")
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointCapacityExceeded), "got %v", err)
	})

	t.Run("401 is unauthorized", func(t *testing.T) {
		err, _ := vendorErr(t, v, "eth_blockNumber", 401, -32000, "bad token", "")
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointUnauthorized), "got %v", err)
	})

	t.Run("other status and nil response are generic", func(t *testing.T) {
		svtCheckDataOnly(t, v)
		jrr, err := common.NewJsonRpcResponse(1, nil, common.NewErrJsonRpcExceptionExternal(-32000, "x", "d"))
		require.NoError(t, err)
		details := map[string]interface{}{}
		assert.NoError(t, v.GetVendorSpecificErrorIfAny(svtReq(), nil, jrr, details))
		assert.Equal(t, "d", details["data"])
	})
}

func TestHolosolVendor_OwnsUpstream(t *testing.T) {
	svtAssertOwns(t, CreateHolosolVendor(), map[string]bool{
		"holosol://hs_test":                      true,
		"evm+holosol://hs_test":                  true,
		"https://holosol.xyz/evm/base":           true,
		"https://holosol.xyz/s/hs_test/evm/base": true,
		"https://chi1.holosol.xyz/evm/base":      true,
		"https://rpc.ankr.com/eth/key":           false,
	})
}
