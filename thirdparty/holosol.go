package thirdparty

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
)

// holosolNetworks maps EVM chain IDs to Holosol SuperRPC path slugs.
// Full URLs:
//   - Session plain URL (hs_...): https://holosol.xyz/s/{token}/evm/{slug}
//   - Direct or trial URL:        https://holosol.xyz/evm/{slug}
//
// Machine-readable discovery manifest: https://holosol.xyz/.well-known/x402.json
var holosolNetworks = map[int64]string{
	1:     "ethereum",
	10:    "optimism",
	56:    "bnb",
	137:   "polygon",
	143:   "monad",
	196:   "xlayer",
	999:   "hyperevm",
	1329:  "sei",
	4663:  "robinhood",
	8453:  "base",
	42161: "arbitrum",
	43114: "avalanche",
	99901: "elysium",
}

const (
	holosolOrigin       = "https://holosol.xyz"
	holosolManifestURL  = "https://holosol.xyz/.well-known/x402.json"
	holosolClaimURL     = "https://holosol.xyz/x402/claim"
	holosolPricingURL   = "https://holosol.xyz/x402/pricing"
	holosolTreasuryEvm  = "0x8A193833B5a78dB53E70e3a4a4f9bbb5975F3FC1"
	holosolTrialKeyName = "trial"
)

type HolosolVendor struct {
	common.Vendor
}

func CreateHolosolVendor() common.Vendor {
	return &HolosolVendor{}
}

func (v *HolosolVendor) Name() string {
	return "holosol"
}

func (v *HolosolVendor) SupportsNetwork(ctx context.Context, logger *zerolog.Logger, settings common.VendorSettings, networkId string) (bool, error) {
	if !strings.HasPrefix(networkId, "evm:") {
		return false, nil
	}

	chainID, err := strconv.ParseInt(strings.TrimPrefix(networkId, "evm:"), 10, 64)
	if err != nil {
		return false, err
	}
	_, ok := holosolNetworks[chainID]
	return ok, nil
}

func (v *HolosolVendor) GenerateConfigs(ctx context.Context, logger *zerolog.Logger, upstream *common.UpstreamConfig, settings common.VendorSettings) ([]*common.UpstreamConfig, error) {
	if upstream.JsonRpc == nil {
		upstream.JsonRpc = &common.JsonRpcUpstreamConfig{}
	}

	if upstream.Endpoint == "" {
		apiKey, _ := settings["apiKey"].(string)
		apiKey = strings.TrimSpace(apiKey)
		if apiKey == "" {
			apiKey = holosolTrialKeyName
		}

		if upstream.Evm == nil {
			return nil, fmt.Errorf("holosol vendor requires upstream.evm to be defined")
		}
		chainID := upstream.Evm.ChainId
		if chainID == 0 {
			return nil, fmt.Errorf("holosol vendor requires upstream.evm.chainId to be defined")
		}

		slug, ok := holosolNetworks[chainID]
		if !ok {
			return nil, nil
		}

		var endpointStr string
		if strings.HasPrefix(apiKey, "hs_") {
			// Zero-SDK plain session URL minted via POST https://holosol.xyz/x402/claim
			endpointStr = fmt.Sprintf("%s/s/%s/evm/%s", holosolOrigin, apiKey, slug)
		} else {
			endpointStr = fmt.Sprintf("%s/evm/%s", holosolOrigin, slug)
		}

		parsedURL, err := url.Parse(endpointStr)
		if err != nil {
			return nil, err
		}

		upstream.Endpoint = parsedURL.String()
		upstream.Type = common.UpstreamTypeEvm

		if upstream.Evm.GetLogsAutoSplittingRangeThreshold == 0 {
			upstream.Evm.GetLogsAutoSplittingRangeThreshold = 500000
		}

		// Only inject a vendor header when the key is not an hs_ session token.
		// Copy inherited headers first: defaults/overrides may share a headers
		// map with sibling upstreams, and adding credentials to it in place
		// would leak the key to unrelated hosts.
		if !strings.HasPrefix(apiKey, "hs_") {
			headers := make(map[string]string, len(upstream.JsonRpc.Headers)+1)
			for k, v := range upstream.JsonRpc.Headers {
				headers[k] = v
			}
			upstream.JsonRpc.Headers = headers

			if apiKey == holosolTrialKeyName {
				if headers["X-Holosol-Trial"] == "" && headers["x-holosol-trial"] == "" {
					headers["X-Holosol-Trial"] = "1"
				}
			} else if headers["Authorization"] == "" && headers["authorization"] == "" {
				headers["Authorization"] = "Bearer " + apiKey
			}
		}
	}

	return []*common.UpstreamConfig{upstream}, nil
}

func (v *HolosolVendor) GetVendorSpecificErrorIfAny(req *common.NormalizedRequest, resp *http.Response, jrr interface{}, details map[string]interface{}) error {
	bodyMap, ok := jrr.(*common.JsonRpcResponse)
	if !ok {
		return nil
	}

	err := bodyMap.Error
	if err.Data != "" {
		details["data"] = err.Data
	}

	if resp == nil {
		return nil
	}

	switch resp.StatusCode {
	case http.StatusPaymentRequired: // 402: x402 v2 payment required or session credits exhausted
		details["paymentManifestUrl"] = holosolManifestURL
		details["paymentClaimUrl"] = holosolClaimURL
		details["pricingUrl"] = holosolPricingURL
		details["treasuryEvmAddress"] = holosolTreasuryEvm
		return common.NewErrEndpointBillingIssue(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorCapacityExceeded),
				common.JsonRpcErrorCapacityExceeded,
				"holosol x402 credits required; top up via https://holosol.xyz/x402/claim: "+err.Message,
				nil,
				details,
			),
		)
	case http.StatusTooManyRequests: // 429
		return common.NewErrEndpointCapacityExceeded(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorCapacityExceeded),
				common.JsonRpcErrorCapacityExceeded,
				err.Message,
				nil,
				details,
			),
		)
	case http.StatusUnauthorized: // 401
		return common.NewErrEndpointUnauthorized(
			common.NewErrJsonRpcExceptionInternal(
				int(common.JsonRpcErrorUnauthorized),
				common.JsonRpcErrorUnauthorized,
				err.Message,
				nil,
				details,
			),
		)
	}

	return nil
}

func (v *HolosolVendor) OwnsUpstream(ups *common.UpstreamConfig) bool {
	return strings.HasPrefix(ups.Endpoint, "holosol://") ||
		strings.HasPrefix(ups.Endpoint, "evm+holosol://") ||
		strings.Contains(ups.Endpoint, "holosol.xyz")
}
