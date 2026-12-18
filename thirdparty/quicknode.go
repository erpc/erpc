package thirdparty

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"golang.org/x/sync/semaphore"
)

// QuicknodeVendor uses RemoteDataCache for lock-free, async-refresh access
// to the per-apiKey endpoint list AND the per-chain credit-unit table (from
// QuickNode's Admin API). See remote_cache.go for the request-path safety
// rule.
type QuicknodeVendor struct {
	common.Vendor
	cache *RemoteDataCache[[]*QuicknodeEndpoint]
	// cuCache holds the per-method credit table keyed by numeric chain ID
	// (as a string). Populated from GET /v0/api-credits/{slug}; CreditUnits
	// reads it lock-free and falls back to quicknodeCreditUnits.
	cuCache *RemoteDataCache[map[string]int64]
	// usageCache holds the account's current-period usage keyed by admin
	// apiKey, from GET /v0/usage/rpc; CreditUsage reads it lock-free.
	usageCache *RemoteDataCache[common.CreditUsage]
	// accountEndpoints holds every endpoint name on the account keyed by
	// admin apiKey, so CreditUsage paces only upstreams that bill to it.
	accountEndpoints *RemoteDataCache[map[string]struct{}]
}

// quicknodeCreditUnits is the built-in FALLBACK API-credit model
// (https://www.quicknode.com/api-credits, 2026-07-10): a base cost per
// method on EVM chains (20 credits on the Ethereum tier), 2x for Advanced
// APIs (debug/trace family) and 4x for Large Calls (trace replays). At
// runtime the vendor prefers the account-accurate per-method table fetched
// from QuickNode's Admin API (see creditUnitsTable); this map is used on
// cold start and whenever that fetch is unavailable. Values are QuickNode
// credits, not money.
var quicknodeCreditUnits = map[string]int64{
	"*":                             20,
	"debug_traceBlockByHash":        40,
	"debug_traceBlockByNumber":      40,
	"debug_traceCall":               40,
	"debug_traceTransaction":        40,
	"trace_block":                   40,
	"trace_call":                    40,
	"trace_filter":                  40,
	"trace_transaction":             40,
	"trace_replayBlockTransactions": 80,
	"trace_replayTransaction":       80,
}

// quicknodeSvmCreditUnits is QuickNode's Solana credit table, from the Admin
// API (GET /v0/api-credits/sol, 2026-12-02): 30 credits per standard method,
// 60 for the DAS (digital asset) API. Shipped static because SVM upstreams
// carry no account key for the live fetch.
var quicknodeSvmCreditUnits = map[string]int64{
	"*":                         30,
	"getAsset":                  60,
	"getAssetProof":             60,
	"getAssetProofs":            60,
	"getAssetSignatures":        60,
	"getAssets":                 60,
	"getAssetsByAuthority":      60,
	"getAssetsByCreator":        60,
	"getAssetsByGroup":          60,
	"getAssetsByOwner":          60,
	"getNftEditions":            60,
	"getTokenAccounts":          60,
	"searchAssets":              60,
	"getTransactionsForAddress": 120,
}

// DefaultQuicknodeCreditUnitsRecheckInterval is how long a fetched per-chain
// CU table is treated as fresh before an async refresh is triggered.
const DefaultQuicknodeCreditUnitsRecheckInterval = 7 * 24 * time.Hour

// quicknodeApiCreditsBaseURL is the QuickNode Admin API endpoint returning a
// per-method credit table for a chain slug (GET .../{slug}, header
// x-api-key). Costs are for the account's billing version, so the table is
// fetched per account+chain rather than shipped static. Declared as a var so
// tests can point it at a mock server.
var quicknodeApiCreditsBaseURL = "https://api.quicknode.com/v0/api-credits/" // #nosec G101 -- public API base URL, not a credential (gosec matches "Credits" in the name)

// CreditUnits implements common.CreditUnitsProvider: QuickNode's credit model
// (account-accurate table from the Admin API when available, built-in
// fallback otherwise), overridable per method via
// `providers[].settings.creditUnits`.
func (v *QuicknodeVendor) CreditUnits(req *common.NormalizedRequest, upstream *common.UpstreamConfig) int64 {
	method, _ := req.Method()
	var override map[string]int64
	if upstream != nil {
		override = upstream.CreditUnits
	}
	return common.ResolveCreditUnits(v.creditUnitsTable(upstream), override, method)
}

// creditUnitsTable returns the account-accurate per-method table fetched from
// the Admin API for the upstream's chain, or the built-in fallback; SVM
// upstreams always use the built-in Solana table. Pure, lock-free read — the
// hot path never triggers I/O (the fetch is kicked off from SupportsNetwork /
// GenerateConfigs; see refreshCreditUnitsAsync).
func (v *QuicknodeVendor) creditUnitsTable(upstream *common.UpstreamConfig) map[string]int64 {
	if upstream != nil && upstream.Type == common.UpstreamTypeSvm {
		return quicknodeSvmCreditUnits
	}
	if v == nil || v.cuCache == nil || upstream == nil || upstream.Evm == nil || upstream.Evm.ChainId == 0 {
		return quicknodeCreditUnits
	}
	key := strconv.FormatInt(upstream.Evm.ChainId, 10)
	table, _ := v.cuCache.Lookup(key, DefaultQuicknodeCreditUnitsRecheckInterval)
	if table == nil {
		return quicknodeCreditUnits
	}
	return table
}

// chainSlug maps a numeric chain ID to QuickNode's chain slug using the
// already-discovered endpoint list (each endpoint carries both the probed
// ChainID and the Chain slug). Returns "" when the endpoints aren't cached
// yet or none match — the CU fetch is then skipped and CreditUnits falls back
// to the built-in table until a later cycle.
func (v *QuicknodeVendor) chainSlug(apiKey string, chainID int64) string {
	endpoints, _ := v.cache.Lookup(apiKey, DefaultQuicknodeRecheckInterval)
	for _, e := range endpoints {
		if e != nil && e.ChainID == chainID && e.Chain != "" {
			return e.Chain
		}
	}
	return ""
}

// refreshCreditUnitsAsync kicks off a non-blocking, single-flight refresh of
// the per-chain CU table when the cached snapshot is missing or stale. Called
// from SupportsNetwork / GenerateConfigs — the hot-path-safe lifecycle points
// that already have the account apiKey and the chain context — so the table
// tracks the account's billing version without a redeploy and without ever
// fetching from the request hot path (see remote_cache.go).
func (v *QuicknodeVendor) refreshCreditUnitsAsync(logger *zerolog.Logger, apiKey string, chainID int64) {
	if v == nil || v.cuCache == nil || apiKey == "" || chainID == 0 {
		return
	}
	key := strconv.FormatInt(chainID, 10)
	if _, fresh := v.cuCache.Lookup(key, DefaultQuicknodeCreditUnitsRecheckInterval); fresh {
		return
	}
	slug := v.chainSlug(apiKey, chainID)
	if slug == "" {
		return // endpoints not discovered yet; retry on a later cycle
	}
	v.cuCache.TriggerAsyncRefresh(logger, key, func(ctx context.Context) (map[string]int64, error) {
		return fetchQuicknodeCreditUnits(ctx, apiKey, slug)
	})
}

// fetchQuicknodeCreditUnits calls the Admin API for one chain slug and merges
// the returned per-method credits over the built-in table (so a partial
// response never loses coverage or the "*" fallback). Run in the
// RemoteDataCache refresh goroutine with a self-contained timeout ctx.
//
// Response shape confirmed against the live Admin API (2026-08-02):
// {"data":[{"method":<string>,"credits":<int>}],"error":<null|string>} — one
// row per method, integer credits, error null on success. The short slug from
// /v0/endpoints (e.g. "eth", "matic", "ftm") is a valid api-credits path and
// returns real data; costs vary per chain (base eth_call is 20 on Ethereum
// but 40 on Fantom, 30 on Gnosis, 50 on Polygon zkEVM), which is why the
// table is cached per chain ID rather than shipped static.
func fetchQuicknodeCreditUnits(ctx context.Context, apiKey, slug string) (map[string]int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, quicknodeApiCreditsBaseURL+url.PathEscape(slug), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("x-api-key", apiKey)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("quicknode api-credits returned status %d for chain %q", resp.StatusCode, slug)
	}

	var body struct {
		Data []struct {
			Method  string `json:"method"`
			Credits int64  `json:"credits"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := common.SonicCfg.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("failed to decode quicknode api-credits response: %w", err)
	}
	if body.Error != "" {
		return nil, fmt.Errorf("quicknode api-credits error: %s", body.Error)
	}

	parsed := make(map[string]int64, len(body.Data))
	for _, d := range body.Data {
		if d.Method != "" {
			parsed[d.Method] = d.Credits
		}
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("quicknode api-credits: no methods returned for chain %q", slug)
	}

	return mergeCreditUnits(quicknodeCreditUnits, parsed), nil
}

// DefaultQuicknodeUsageRecheckInterval is how long a fetched account usage
// reading is fresh. The reading moves in hourly buckets, so polling faster
// buys nothing.
const DefaultQuicknodeUsageRecheckInterval = 5 * time.Minute

// quicknodeUsageLag is how far behind its fetch a usage reading is complete.
// QuickNode counts usage in hourly buckets published after the hour closes,
// so the open hour plus the publish delay leave up to about 3 h uncounted.
// Too short reads uncounted usage as unspent credit; too long only lowers the
// pace's early-period fill slightly.
const quicknodeUsageLag = 3 * time.Hour

// quicknodeUsageURL returns account-wide credits used in the current billing
// period. Declared as a var so tests can point it at a mock server.
var quicknodeUsageURL = "https://api.quicknode.com/v0/usage/rpc"

// CreditUsage implements common.CreditUsageProvider. Lock-free read of the
// last usage reading and of the allowance account's endpoint list; stale or
// missing ones trigger a background refresh. An upstream whose host is not
// one of that account's endpoints (a second QuickNode account) gets ok=false:
// its traffic bills elsewhere and must not be paced against this allowance.
func (v *QuicknodeVendor) CreditUsage(logger *zerolog.Logger, upstream *common.UpstreamConfig) (common.CreditUsage, bool) {
	if v == nil || v.usageCache == nil || upstream == nil || upstream.CreditAllowance == nil || upstream.CreditAllowance.ApiKey == "" {
		return common.CreditUsage{}, false
	}
	apiKey := upstream.CreditAllowance.ApiKey
	if !v.accountOwnsEndpoint(logger, apiKey, upstream.Endpoint) {
		return common.CreditUsage{}, false
	}
	usage, fresh := v.usageCache.Lookup(apiKey, DefaultQuicknodeUsageRecheckInterval)
	if !fresh {
		v.usageCache.TriggerAsyncRefresh(logger, apiKey, func(ctx context.Context) (common.CreditUsage, error) {
			return fetchQuicknodeUsage(ctx, apiKey)
		})
	}
	return usage, !usage.FetchedAt.IsZero()
}

// accountOwnsEndpoint reports whether endpoint's name is one of the
// account's endpoints (/v0/endpoints, unfiltered, refreshed hourly). Unknown
// (list not fetched yet) is false. Kept apart from the discovery cache,
// which is tag-filtered and probes every endpoint's chain ID.
func (v *QuicknodeVendor) accountOwnsEndpoint(logger *zerolog.Logger, apiKey, endpoint string) bool {
	name := quicknodeEndpointName(endpoint)
	if name == "" {
		return false
	}
	names, fresh := v.accountEndpoints.Lookup(apiKey, DefaultQuicknodeRecheckInterval)
	if !fresh {
		v.accountEndpoints.TriggerAsyncRefresh(logger, apiKey, func(ctx context.Context) (map[string]struct{}, error) {
			endpoints, err := v.fetchEndpoints(ctx, apiKey, nil)
			if err != nil {
				return nil, err
			}
			out := make(map[string]struct{}, len(endpoints))
			for _, ep := range endpoints {
				if n := quicknodeEndpointName(ep.HttpUrl); n != "" {
					out[n] = struct{}{}
				}
			}
			return out, nil
		})
	}
	_, ok := names[name]
	return ok
}

// quicknodeEndpointName is the endpoint's account-unique name: the first
// host label of a *.quiknode.pro URL ("burned-nameless-wildflower" in
// https://burned-nameless-wildflower.ink-mainnet.quiknode.pro/<token>/).
// A proxied URL carries the QuickNode URL in its path or query; the host
// is still the text after the last '/' before ".quiknode.pro".
func quicknodeEndpointName(endpoint string) string {
	at := strings.Index(endpoint, ".quiknode.pro")
	if at < 0 {
		return ""
	}
	host := endpoint[strings.LastIndexByte(endpoint[:at], '/')+1 : at]
	if dot := strings.IndexByte(host, '.'); dot >= 0 {
		return host[:dot]
	}
	return host
}

// fetchQuicknodeUsage reads GET /v0/usage/rpc. Live shape (2026-10-19):
// {"data":{"start_time":<unix>,"end_time":<unix now>,"credits_used":<int>,
// "limit":<int>,...},"error":null}. end_time is the query time, not the
// period end, and limit is the plan's base limit, not a prepaid commit, so
// the period end is start + 1 calendar month and the allowance is config.
func fetchQuicknodeUsage(ctx context.Context, apiKey string) (common.CreditUsage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, quicknodeUsageURL, nil)
	if err != nil {
		return common.CreditUsage{}, err
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("x-api-key", apiKey)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return common.CreditUsage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return common.CreditUsage{}, fmt.Errorf("quicknode usage returned status %d", resp.StatusCode)
	}

	var body struct {
		Data *struct {
			StartTime   int64 `json:"start_time"`
			CreditsUsed int64 `json:"credits_used"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := common.SonicCfg.NewDecoder(resp.Body).Decode(&body); err != nil {
		return common.CreditUsage{}, fmt.Errorf("failed to decode quicknode usage response: %w", err)
	}
	if body.Error != "" {
		return common.CreditUsage{}, fmt.Errorf("quicknode usage error: %s", body.Error)
	}
	if body.Data == nil || body.Data.StartTime <= 0 {
		return common.CreditUsage{}, fmt.Errorf("quicknode usage: no billing period in response")
	}
	start := time.Unix(body.Data.StartTime, 0).UTC()
	now := time.Now()
	return common.CreditUsage{
		Used:           body.Data.CreditsUsed,
		PeriodStart:    start,
		PeriodEnd:      start.AddDate(0, 1, 0),
		FetchedAt:      now,
		CountedThrough: now.Add(-quicknodeUsageLag),
	}, nil
}

type QuicknodeEndpoint struct {
	ID      string `json:"id"`
	HttpUrl string `json:"http_url"`
	// Chain is QuickNode's canonical chain slug (e.g. "ethereum"), used as
	// the path param for GET /v0/api-credits/{chain}. ChainID is discovered
	// separately via an eth_chainId probe, so the two together map a numeric
	// chain ID to the slug the credit API expects.
	Chain   string `json:"chain"`
	ChainID int64  `json:"-"`
}

type QuicknodeEndpointsResponse struct {
	Data  []*QuicknodeEndpoint `json:"data"`
	Error string               `json:"error,omitempty"`
}

type QuicknodeFilterParams struct {
	TagIDs    []int
	TagLabels []string
}

const DefaultQuicknodeRecheckInterval = 1 * time.Hour

func CreateQuicknodeVendor() common.Vendor {
	return &QuicknodeVendor{
		cache:            NewRemoteDataCache[[]*QuicknodeEndpoint]("quicknode"),
		cuCache:          NewRemoteDataCache[map[string]int64]("quicknode-cu"),
		usageCache:       NewRemoteDataCache[common.CreditUsage]("quicknode-usage"),
		accountEndpoints: NewRemoteDataCache[map[string]struct{}]("quicknode-account-endpoints"),
	}
}

func (v *QuicknodeVendor) Name() string {
	return "quicknode"
}

func (v *QuicknodeVendor) extractFilterParams(settings common.VendorSettings) *QuicknodeFilterParams {
	params := &QuicknodeFilterParams{}

	// Extract tagIds - can be a single integer or array of integers
	if tagIds, ok := settings["tagIds"]; ok && tagIds != nil {
		switch val := tagIds.(type) {
		case int:
			params.TagIDs = []int{val}
		case []int:
			params.TagIDs = val
		case []interface{}:
			for _, id := range val {
				if intVal, ok := id.(int); ok {
					params.TagIDs = append(params.TagIDs, intVal)
				}
			}
		}
	}

	// Extract tagLabels - can be a single string or array of strings
	if tagLabels, ok := settings["tagLabels"]; ok && tagLabels != nil {
		switch val := tagLabels.(type) {
		case string:
			params.TagLabels = []string{val}
		case []string:
			params.TagLabels = val
		case []interface{}:
			for _, label := range val {
				if strLabel, ok := label.(string); ok {
					params.TagLabels = append(params.TagLabels, strLabel)
				}
			}
		}
	}

	return params
}

// SupportsNetwork answers the routing-time question "does this vendor
// handle this network?" — on the request hot path. It MUST NOT block on a
// mutex or an HTTP call. Reads are lock-free via RemoteDataCache; staleness
// triggers an async refresh; cold start returns ErrRemoteCacheCold so the
// bootstrap auto-retry loop reschedules.
func (v *QuicknodeVendor) SupportsNetwork(ctx context.Context, logger *zerolog.Logger, settings common.VendorSettings, networkId string) (bool, error) {
	if !strings.HasPrefix(networkId, "evm:") {
		return false, nil
	}

	chainID, err := strconv.ParseInt(strings.TrimPrefix(networkId, "evm:"), 10, 64)
	if err != nil {
		return false, err
	}

	apiKey, ok := settings["apiKey"].(string)
	if !ok || apiKey == "" {
		return false, nil
	}

	recheckInterval := DefaultQuicknodeRecheckInterval
	if interval, ok := settings["recheckInterval"].(time.Duration); ok {
		recheckInterval = interval
	}

	endpoints, ok := v.resolveEndpoints(logger, apiKey, recheckInterval, settings)
	if !ok {
		return false, ErrRemoteCacheCold
	}
	// Refresh the account-accurate CU table for this chain off the hot path.
	v.refreshCreditUnitsAsync(logger, apiKey, chainID)
	for _, endpoint := range endpoints {
		if endpoint.ChainID == chainID && endpoint.HttpUrl != "" {
			return true, nil
		}
	}
	return false, nil
}

// GenerateConfigs builds upstream configurations for the given network.
// Static Endpoint is in-memory only; dynamic discovery uses the same
// lock-free snapshot as SupportsNetwork.
func (v *QuicknodeVendor) GenerateConfigs(ctx context.Context, logger *zerolog.Logger, upstream *common.UpstreamConfig, settings common.VendorSettings) ([]*common.UpstreamConfig, error) {
	if upstream.JsonRpc == nil {
		upstream.JsonRpc = &common.JsonRpcUpstreamConfig{}
	}

	if upstream.Endpoint == "" {
		apiKey, ok := settings["apiKey"].(string)
		if !ok || apiKey == "" {
			return nil, fmt.Errorf("apiKey is required in quicknode settings")
		}
		if upstream.Evm == nil {
			return nil, fmt.Errorf("quicknode vendor requires upstream.evm to be defined")
		}
		chainID := upstream.Evm.ChainId
		if chainID == 0 {
			return nil, fmt.Errorf("quicknode vendor requires upstream.evm.chainId to be defined")
		}

		recheckInterval := DefaultQuicknodeRecheckInterval
		if interval, ok := settings["recheckInterval"].(time.Duration); ok {
			recheckInterval = interval
		}

		endpoints, ok := v.resolveEndpoints(logger, apiKey, recheckInterval, settings)
		if !ok {
			return nil, ErrRemoteCacheCold
		}
		// Endpoints (with chain slugs) are now discovered — refresh the
		// account-accurate CU table for this chain off the hot path.
		v.refreshCreditUnitsAsync(logger, apiKey, chainID)

		var upstreams []*common.UpstreamConfig
		for _, endpoint := range endpoints {
			if endpoint.ChainID == chainID && endpoint.HttpUrl != "" {
				upsCopy := upstream.Copy()
				if upstream.Id != "" {
					upsCopy.Id = fmt.Sprintf("%s-%s", upstream.Id, endpoint.ID)
				} else {
					upsCopy.Id = fmt.Sprintf("quicknode-%d-%s", chainID, endpoint.ID)
				}
				upsCopy.Endpoint = endpoint.HttpUrl
				upsCopy.Type = common.UpstreamTypeEvm
				upstreams = append(upstreams, upsCopy)
			}
		}
		return upstreams, nil
	}
	return []*common.UpstreamConfig{upstream}, nil
}

// resolveEndpoints does a lock-free Lookup, kicks off an async refresh on
// staleness, and returns (endpoints, true) on hit or (nil, false) on cold
// start. See remote_cache.go for the request-path safety rule.
func (v *QuicknodeVendor) resolveEndpoints(logger *zerolog.Logger, apiKey string, recheckInterval time.Duration, settings common.VendorSettings) ([]*QuicknodeEndpoint, bool) {
	endpoints, fresh := v.cache.Lookup(apiKey, recheckInterval)
	if !fresh {
		filterParams := v.extractFilterParams(settings)
		v.cache.TriggerAsyncRefresh(logger, apiKey, func(ctx context.Context) ([]*QuicknodeEndpoint, error) {
			fetched, err := v.fetchEndpoints(ctx, apiKey, filterParams)
			if err != nil {
				return nil, err
			}
			if err := v.fetchChainIDs(ctx, logger, fetched); err != nil {
				// Partial success: chain ID fetches may individually fail
				// without invalidating the rest of the data.
				logger.Warn().Err(err).Msg("some quicknode chain ID fetches failed; continuing with available data")
			}
			return fetched, nil
		})
	}
	if endpoints == nil {
		return nil, false
	}
	return endpoints, true
}

// quicknodeEndpointsURL lists the account's endpoints. A var so tests can
// point it at a mock server.
var quicknodeEndpointsURL = "https://api.quicknode.com/v0/endpoints"

func (v *QuicknodeVendor) fetchEndpoints(ctx context.Context, apiKey string, filterParams *QuicknodeFilterParams) ([]*QuicknodeEndpoint, error) {
	var allEndpoints []*QuicknodeEndpoint

	// Build URL with pagination
	baseURL := quicknodeEndpointsURL
	limit := 100
	offset := 0

	httpClient := &http.Client{
		Timeout: 30 * time.Second,
	}

	for {
		// Build URL with query parameters
		params := url.Values{}
		params.Set("limit", strconv.Itoa(limit))
		params.Set("offset", strconv.Itoa(offset))

		// Add tag_ids filter if provided (comma-separated list)
		if filterParams != nil && len(filterParams.TagIDs) > 0 {
			tagIDStrs := make([]string, len(filterParams.TagIDs))
			for i, id := range filterParams.TagIDs {
				tagIDStrs[i] = strconv.Itoa(id)
			}
			params.Set("tag_ids", strings.Join(tagIDStrs, ","))
		}

		// Add tag_labels filter if provided (comma-separated list)
		if filterParams != nil && len(filterParams.TagLabels) > 0 {
			params.Set("tag_labels", strings.Join(filterParams.TagLabels, ","))
		}

		requestURL := baseURL + "?" + params.Encode()

		req, err := http.NewRequestWithContext(ctx, "GET", requestURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		req.Header.Set("x-api-key", apiKey)

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return nil, fmt.Errorf("quicknode API returned status %d: %s", resp.StatusCode, string(body))
		}

		var endpointsResp QuicknodeEndpointsResponse
		if err := common.SonicCfg.NewDecoder(resp.Body).Decode(&endpointsResp); err != nil {
			return nil, fmt.Errorf("failed to decode QuickNode endpoints response: %w", err)
		}

		if endpointsResp.Error != "" {
			return nil, fmt.Errorf("quicknode API error: %s", endpointsResp.Error)
		}

		// Filter out endpoints without HTTP URLs
		for _, endpoint := range endpointsResp.Data {
			if endpoint.HttpUrl != "" {
				allEndpoints = append(allEndpoints, endpoint)
			}
		}

		// Check if we got fewer results than the limit, indicating we've reached the end
		if len(endpointsResp.Data) < limit {
			break
		}

		offset += limit
	}

	return allEndpoints, nil
}

func (v *QuicknodeVendor) fetchChainIDs(ctx context.Context, logger *zerolog.Logger, endpoints []*QuicknodeEndpoint) error {
	// Use semaphore to limit concurrent requests
	sem := semaphore.NewWeighted(10)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errors []error

	httpClient := &http.Client{
		Timeout: 10 * time.Second,
	}

	for _, endpoint := range endpoints {
		if endpoint.HttpUrl == "" {
			continue
		}

		wg.Add(1)
		go func(e *QuicknodeEndpoint) {
			defer wg.Done()

			if err := sem.Acquire(ctx, 1); err != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("failed to acquire semaphore for endpoint %s: %w", e.ID, err))
				mu.Unlock()
				return
			}
			defer sem.Release(1)

			// Make eth_chainId call
			reqBody := []byte(`{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}`)
			req, err := http.NewRequestWithContext(ctx, "POST", e.HttpUrl, bytes.NewReader(reqBody))
			if err != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("failed to create request for endpoint %s: %w", e.ID, err))
				mu.Unlock()
				return
			}

			req.Header.Set("Content-Type", "application/json")

			resp, err := httpClient.Do(req)
			if err != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("failed to fetch chain ID for endpoint %s: %w", e.ID, err))
				mu.Unlock()
				return
			}
			defer resp.Body.Close()

			var result struct {
				Result string `json:"result"`
				Error  *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}

			if err := common.SonicCfg.NewDecoder(resp.Body).Decode(&result); err != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("failed to decode chain ID response for endpoint %s: %w", e.ID, err))
				mu.Unlock()
				return
			}

			if result.Error != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("RPC error for endpoint %s: %s", e.ID, result.Error.Message))
				mu.Unlock()
				return
			}

			// Parse hex chain ID
			chainIDStr := strings.TrimPrefix(result.Result, "0x")
			chainID, err := strconv.ParseInt(chainIDStr, 16, 64)
			if err != nil {
				mu.Lock()
				errors = append(errors, fmt.Errorf("failed to parse chain ID for endpoint %s: %w", e.ID, err))
				mu.Unlock()
				return
			}

			e.ChainID = chainID
		}(endpoint)
	}

	wg.Wait()

	if len(errors) > 0 {
		logger.Warn().Errs("errors", errors).Msg("failed to fetch chain IDs for some QuickNode endpoints")
	}

	return nil
}

func (v *QuicknodeVendor) GetVendorSpecificErrorIfAny(req *common.NormalizedRequest, resp *http.Response, jrr interface{}, details map[string]interface{}) error {
	bodyMap, ok := jrr.(*common.JsonRpcResponse)
	if !ok {
		return nil
	}

	err := bodyMap.Error
	if code := err.Code; code != 0 {
		msg := err.Message
		var details map[string]interface{} = make(map[string]interface{})
		if err.Data != "" {
			details["data"] = err.Data
		}

		method, _ := req.Method()

		if code == -32614 || (method == "eth_getLogs" && strings.Contains(msg, "limited to")) {
			return common.NewErrEndpointRequestTooLarge(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorEvmLargeRange, msg, nil, details),
				common.EvmBlockRangeTooLarge,
			)
		} else if code == -32009 || code == -32007 {
			return common.NewErrEndpointCapacityExceeded(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorCapacityExceeded, msg, nil, details),
			)
		} else if code == -32612 || code == -32613 {
			return common.NewErrEndpointUnsupported(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorCapacityExceeded, msg, nil, details),
			)
		} else if strings.Contains(msg, "failed to parse") {
			// We do not retry on parse errors, as retrying another upstream would not help.
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorParseException, msg, nil, details),
			).WithRetryableTowardNetwork(false)
		} else if code == -32010 { // Transaction cost exceeds current gas limit
			// retrying on gas limit exceeded errors toward other upstreams would be helpful, as max gas limit
			// can be defined per client (reth, geth, parity, etc.) (still needs to be lower than overall block gas limit)
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorClientSideException, msg, nil, details),
			)
		} else if code == -32602 && strings.Contains(msg, "cannot unmarshal hex string") {
			// we do not retry on invalid argument errors, as retrying another upstream would not help.
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorInvalidArgument, msg, nil, details),
			).WithRetryableTowardNetwork(false)
		} else if strings.Contains(msg, "UNAUTHORIZED") {
			return common.NewErrEndpointUnauthorized(
				common.NewErrJsonRpcExceptionInternal(code, common.JsonRpcErrorUnauthorized, msg, nil, details),
			)
		} else if code == 3 {
			return common.NewErrEndpointExecutionException(
				common.NewErrJsonRpcExceptionInternal(
					code,
					common.JsonRpcErrorEvmReverted,
					msg,
					nil,
					details,
				),
			)
		}
	}

	// Other errors can be properly handled by generic error handling
	return nil
}

func (v *QuicknodeVendor) OwnsUpstream(ups *common.UpstreamConfig) bool {
	if strings.HasPrefix(ups.Endpoint, "quicknode://") || strings.HasPrefix(ups.Endpoint, "evm+quicknode://") {
		return true
	}

	return strings.Contains(ups.Endpoint, ".quiknode.pro")
}
