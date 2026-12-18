package thirdparty

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
)

// defaultBlockVectraChains is a built-in snapshot of major EVM networks served
// by BlockVectra (verified against GET https://api.blockvectra.com/v1/chains),
// used on cold start until the first remote catalog fetch succeeds. Networks
// not in this fallback return ErrRemoteCacheCold while the catalog is cold so
// eRPC retries once the catalog loads rather than permanently marking them
// unsupported.
var defaultBlockVectraChains = map[int64]string{
	1:        "eth_mainnet",
	10:       "op_mainnet",
	56:       "bsc_mainnet",
	100:      "gnosis_mainnet",
	130:      "unichain_mainnet",
	137:      "polygon_mainnet",
	143:      "monad_mainnet",
	146:      "sonic_mainnet",
	250:      "fantom_opera_mainnet",
	324:      "zksync_mainnet",
	999:      "hyperevm_mainnet",
	4663:     "robinhood_mainnet",
	5000:     "mantle_mainnet",
	8453:     "base_mainnet",
	34443:    "mode_mainnet",
	42161:    "arb_mainnet",
	42220:    "celo_mainnet",
	43114:    "avax_mainnet",
	57073:    "ink_mainnet",
	59144:    "linea_mainnet",
	80094:    "berachain_mainnet",
	167000:   "taiko_mainnet",
	534352:   "scroll_mainnet",
	7777777:  "zora_mainnet",
	11155111: "eth_sepolia",
	84532:    "base_sepolia_testnet",
	421614:   "arb_sepolia",
}

const blockvectraHost = "api.blockvectra.com"

// blockvectraChainsURL is a var (not const) so tests can point it at a mock server.
var blockvectraChainsURL = "https://" + blockvectraHost + "/v1/chains"

const DefaultBlockVectraRecheckInterval = 24 * time.Hour

// blockvectraChainsResponse is GET /v1/chains:
// {"chains":[{"chain":"eth_mainnet","protocol":"evm","chain_id":1,"jsonrpc":true},...]}.
// Entries are decoded one by one so an entry this vendor cannot read is skipped, not fatal.
type blockvectraChainsResponse struct {
	Chains []json.RawMessage `json:"chains"`
}

// BlockVectraVendor uses RemoteDataCache for lock-free, async-refresh access to
// the chain catalog. See remote_cache.go for the request-path safety rule.
type BlockVectraVendor struct {
	common.Vendor
	cache *RemoteDataCache[map[int64]string]
}

func CreateBlockVectraVendor() common.Vendor {
	return &BlockVectraVendor{
		cache: NewRemoteDataCache[map[int64]string]("blockvectra"),
	}
}

func (v *BlockVectraVendor) Name() string {
	return "blockvectra"
}

func (v *BlockVectraVendor) chainsConfig(settings common.VendorSettings) (string, time.Duration, error) {
	chainsURL, ok := settings["chainsUrl"].(string)
	if !ok || chainsURL == "" {
		chainsURL = blockvectraChainsURL
	}
	if err := validateChainsURL(chainsURL); err != nil {
		return "", 0, err
	}

	recheckInterval, ok := settings["recheckInterval"].(time.Duration)
	if !ok {
		recheckInterval = DefaultBlockVectraRecheckInterval
	}
	return chainsURL, recheckInterval, nil
}

func (v *BlockVectraVendor) SupportsNetwork(ctx context.Context, logger *zerolog.Logger, settings common.VendorSettings, networkId string) (bool, error) {
	if !strings.HasPrefix(networkId, "evm:") {
		return false, nil
	}
	chainID, err := strconv.ParseInt(strings.TrimPrefix(networkId, "evm:"), 10, 64)
	if err != nil {
		return false, err
	}

	chainsURL, recheckInterval, err := v.chainsConfig(settings)
	if err != nil {
		return false, err
	}

	_, ok, err := v.resolveChainSlug(logger, chainsURL, recheckInterval, chainID)
	return ok, err
}

// resolveChainSlug performs a lock-free Lookup, kicks off an async refresh on
// staleness, and answers from the built-in fallback while the cache is cold.
// For chain IDs absent from the fallback while the cache is cold, it returns
// ErrRemoteCacheCold so the provider initializer retries once the catalog lands.
// Never blocks the request hot path on an HTTP call. See remote_cache.go.
func (v *BlockVectraVendor) resolveChainSlug(logger *zerolog.Logger, chainsURL string, recheckInterval time.Duration, chainID int64) (string, bool, error) {
	chains, fresh := v.cache.Lookup(chainsURL, recheckInterval)
	if !fresh {
		v.cache.TriggerAsyncRefresh(logger, chainsURL, func(ctx context.Context) (map[int64]string, error) {
			return v.fetchBlockVectraChains(ctx, logger, chainsURL)
		})
	}
	if chains == nil {
		if slug, ok := defaultBlockVectraChains[chainID]; ok {
			return slug, true, nil
		}
		return "", false, ErrRemoteCacheCold
	}
	slug, ok := chains[chainID]
	return slug, ok, nil
}

func (v *BlockVectraVendor) GenerateConfigs(ctx context.Context, logger *zerolog.Logger, upstream *common.UpstreamConfig, settings common.VendorSettings) ([]*common.UpstreamConfig, error) {
	if upstream.JsonRpc == nil {
		upstream.JsonRpc = &common.JsonRpcUpstreamConfig{}
	}
	if upstream.Endpoint != "" {
		return []*common.UpstreamConfig{upstream}, nil
	}

	apiKey, _ := settings["apiKey"].(string)
	if apiKey == "" {
		return nil, fmt.Errorf("apiKey is required in blockvectra settings")
	}
	if upstream.Evm == nil || upstream.Evm.ChainId == 0 {
		return nil, fmt.Errorf("blockvectra vendor requires upstream.evm.chainId to be defined")
	}

	chainsURL, recheckInterval, err := v.chainsConfig(settings)
	if err != nil {
		return nil, err
	}

	slug, ok, err := v.resolveChainSlug(logger, chainsURL, recheckInterval, upstream.Evm.ChainId)
	if err != nil {
		return nil, err
	}
	if !ok || slug == "" {
		return nil, fmt.Errorf("blockvectra vendor does not support chainId %d", upstream.Evm.ChainId)
	}

	// Pass the key in the endpoint path so eRPC's RedactEndpoint automatically redacts
	// it in logs and avoids mutating shared JsonRpc.Headers maps.
	upstream.Endpoint = fmt.Sprintf("https://%s/v1/%s/%s", blockvectraHost, url.PathEscape(slug), url.PathEscape(apiKey))
	upstream.Type = common.UpstreamTypeEvm

	return []*common.UpstreamConfig{upstream}, nil
}

// GetVendorSpecificErrorIfAny maps BlockVectra-specific JSON-RPC error codes
// that are not covered by the generic EVM error normalizer:
//   - -32011 (state_window): requested block predates the retained state window -> MissingData
//   - -32602 (logs_range_too_large): eth_getLogs block range exceeds chain cap -> RequestTooLarge
//
// Standard HTTP 401/402/429 and JSON-RPC -32005/-32601 errors are deferred to
// the generic normalizer.
func (v *BlockVectraVendor) GetVendorSpecificErrorIfAny(req *common.NormalizedRequest, resp *http.Response, jrr interface{}, details map[string]interface{}) error {
	bodyMap, ok := jrr.(*common.JsonRpcResponse)
	if !ok || bodyMap == nil || bodyMap.Error == nil {
		return nil
	}

	rpcErr := bodyMap.Error
	code := rpcErr.Code
	msg := rpcErr.Message
	if rpcErr.Data != nil && details != nil {
		details["data"] = rpcErr.Data
	}

	if code == -32011 {
		var ups common.Upstream
		if req != nil {
			ups = req.LastUpstream()
		}
		return common.NewErrEndpointMissingData(
			common.NewErrJsonRpcExceptionInternal(
				code,
				common.JsonRpcErrorMissingData,
				msg,
				nil,
				details,
			),
			ups,
		)
	}

	if code == -32602 && strings.Contains(strings.ToLower(msg), "logs_range_too_large") {
		return common.NewErrEndpointRequestTooLarge(
			common.NewErrJsonRpcExceptionInternal(
				code,
				common.JsonRpcErrorEvmLargeRange,
				msg,
				nil,
				details,
			),
			common.EvmBlockRangeTooLarge,
		)
	}

	return nil
}

func (v *BlockVectraVendor) OwnsUpstream(ups *common.UpstreamConfig) bool {
	if strings.HasPrefix(ups.Endpoint, "blockvectra://") || strings.HasPrefix(ups.Endpoint, "evm+blockvectra://") {
		return true
	}
	return strings.Contains(ups.Endpoint, "://"+blockvectraHost+"/")
}

func (v *BlockVectraVendor) fetchBlockVectraChains(ctx context.Context, logger *zerolog.Logger, chainsURL string) (map[int64]string, error) {
	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		},
	}

	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, chainsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("blockvectra chains API returned non-2xx code: %d", resp.StatusCode)
	}

	var body blockvectraChainsResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("failed to parse blockvectra chains response: %w", err)
	}

	chains := make(map[int64]string, len(body.Chains))
	for _, raw := range body.Chains {
		var entry struct {
			Chain    string `json:"chain"`
			Protocol string `json:"protocol"`
			ChainID  int64  `json:"chain_id"`
			JsonRpc  bool   `json:"jsonrpc"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil || entry.Chain == "" {
			logger.Debug().RawJSON("chain", raw).Err(err).Msg("skipping unreadable BlockVectra chain entry")
			continue
		}
		if entry.Protocol != "evm" || !entry.JsonRpc || entry.ChainID <= 0 {
			continue
		}
		if strings.ContainsAny(entry.Chain, "/\\?#@") {
			logger.Debug().Str("chain", entry.Chain).Msg("skipping invalid BlockVectra chain slug")
			continue
		}
		chains[entry.ChainID] = entry.Chain
	}
	if len(chains) == 0 {
		return nil, fmt.Errorf("blockvectra chains response lists no evm chains")
	}

	logger.Info().Int("count", len(chains)).Str("url", chainsURL).Msg("successfully fetched BlockVectra chains")
	return chains, nil
}
