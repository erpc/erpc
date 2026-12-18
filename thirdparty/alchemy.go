package thirdparty

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	archEvm "github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
)

var defaultAlchemyNetworkSubdomains = map[int64]string{
	1:          "eth-mainnet",
	11155111:   "eth-sepolia",
	560048:     "eth-hoodi",
	10:         "opt-mainnet",
	11155420:   "opt-sepolia",
	137:        "polygon-mainnet",
	80002:      "polygon-amoy",
	42161:      "arb-mainnet",
	421614:     "arb-sepolia",
	8453:       "base-mainnet",
	84532:      "base-sepolia",
	324:        "zksync-mainnet",
	300:        "zksync-sepolia",
	7777777:    "zora-mainnet",
	999999999:  "zora-sepolia",
	81457:      "blast-mainnet",
	168587773:  "blast-sepolia",
	534352:     "scroll-mainnet",
	534351:     "scroll-sepolia",
	59144:      "linea-mainnet",
	59141:      "linea-sepolia",
	100:        "gnosis-mainnet",
	10200:      "gnosis-chiado",
	5000:       "mantle-mainnet",
	5003:       "mantle-sepolia",
	42220:      "celo-mainnet",
	11142220:   "celo-sepolia",
	56:         "bnb-mainnet",
	97:         "bnb-testnet",
	43114:      "avax-mainnet",
	43113:      "avax-fuji",
	1088:       "metis-mainnet",
	204:        "opbnb-mainnet",
	5611:       "opbnb-testnet",
	592:        "astar-mainnet",
	1101:       "polygonzkevm-mainnet",
	2442:       "polygonzkevm-cardona",
	7000:       "zetachain-mainnet",
	7001:       "zetachain-testnet",
	747:        "flow-mainnet",
	545:        "flow-testnet",
	480:        "worldchain-mainnet",
	4801:       "worldchain-sepolia",
	252:        "frax-mainnet",
	2523:       "frax-sepolia",
	288:        "boba-mainnet",
	28882:      "boba-sepolia",
	1329:       "sei-mainnet",
	1328:       "sei-testnet",
	80094:      "berachain-mainnet",
	80069:      "berachain-bepolia",
	360:        "shape-mainnet",
	11011:      "shape-sepolia",
	60808:      "bob-mainnet",
	808813:     "bob-sepolia",
	34443:      "mode-mainnet",
	919:        "mode-sepolia",
	69000:      "anime-mainnet",
	33139:      "apechain-mainnet",
	33111:      "apechain-curtis",
	232:        "lens-mainnet",
	37111:      "lens-sepolia",
	1868:       "soneium-mainnet",
	1946:       "soneium-minato",
	30:         "rootstock-mainnet",
	31:         "rootstock-testnet",
	130:        "unichain-mainnet",
	1301:       "unichain-sepolia",
	146:        "sonic-mainnet",
	14601:      "sonic-testnet",
	57054:      "sonic-blaze",
	2741:       "abstract-mainnet",
	11124:      "abstract-testnet",
	143:        "monad-mainnet",
	10143:      "monad-testnet",
	5330:       "superseed-mainnet",
	53302:      "superseed-sepolia",
	57073:      "ink-mainnet",
	763373:     "ink-sepolia",
	2020:       "ronin-mainnet",
	202601:     "ronin-saigon",
	6985385:    "humanity-mainnet",
	7080969:    "humanity-testnet",
	1514:       "story-mainnet",
	1315:       "story-aeneid",
	999:        "hyperliquid-mainnet",
	998:        "hyperliquid-testnet",
	9745:       "plasma-mainnet",
	9746:       "plasma-testnet",
	4157:       "crossfi-testnet",
	4158:       "crossfi-mainnet",
	5371:       "settlus-mainnet",
	5373:       "settlus-septestnet",
	3637:       "botanix-mainnet",
	3636:       "botanix-testnet",
	613419:     "galactica-mainnet",
	843843:     "galactica-cassiopeia",
	510:        "synd-mainnet",
	36900:      "adi-mainnet",
	99999:      "adi-testnet",
	988:        "stable-mainnet",
	2201:       "stable-testnet",
	510525:     "clankermon-mainnet",
	4114:       "citrea-mainnet",
	5115:       "citrea-testnet",
	5042002:    "arc-testnet",
	1284:       "moonbeam-mainnet",
	685685:     "gensyn-testnet",
	11155931:   "rise-testnet",
	6343:       "megaeth-testnet",
	323432:     "worldmobile-testnet",
	869:        "worldmobilechain-mainnet",
	666666666:  "degen-mainnet",
	196:        "xlayer-mainnet",
	1952:       "xlayer-testnet",
	1776:       "injective-mainnet",
	1439:       "injective-testnet",
	42018:      "mythos-mainnet",
	4326:       "megaeth-mainnet",
	4153:       "rise-mainnet",
	4217:       "tempo-mainnet",
	42431:      "tempo-moderato",
	46630:      "robinhood-testnet",
	685689:     "gensyn-mainnet",
	1672:       "pharos-mainnet",
	688689:     "pharos-atlantic",
	747474:     "katana-mainnet",
	737373:     "katana-bokuto",
	5734951:    "jovay-mainnet",
	2019775:    "jovay-testnet",
	351243127:  "xmtp-ropsten",
	728126428:  "tron-mainnet",
	3448148188: "tron-testnet",
}

// alchemyCollidingChainIds holds chain ids under which Alchemy serves a
// different chain than the one that id usually names. eth_chainId cannot tell
// the two apart, so an auto-discovered upstream would serve another chain's
// blocks.
var alchemyCollidingChainIds = map[int64]struct{}{
	6900: {}, // Alchemy: anime-sepolia testnet; 6900 is Nibiru mainnet
}

const DefaultAlchemyRecheckInterval = 24 * time.Hour

// alchemyApiUrl is the tRPC endpoint used to discover Alchemy networks.
// Declared as var (not const) so tests can point it at a mock server.
var alchemyApiUrl = "https://app-api.alchemy.com/trpc/config.getNetworkConfig"

type alchemyNetworkConfigResponse struct {
	Result struct {
		Data []struct {
			NetworkChainID int64  `json:"networkChainId"`
			KebabCaseID    string `json:"kebabCaseId"`
		} `json:"data"`
	} `json:"result"`
}

// AlchemyVendor uses RemoteDataCache for lock-free, async-refresh access to
// the network list, the per-method credit-unit table, and the team's usage
// and app keys. See remote_cache.go for the request-path safety rule.
type AlchemyVendor struct {
	common.Vendor
	cache   *RemoteDataCache[map[int64]string]
	cuCache *RemoteDataCache[alchemyCreditTables]
	// usageCache holds the team's current-period CU usage keyed by admin
	// access key, from GET /v1/usage/summary; CreditUsage reads it lock-free.
	usageCache *RemoteDataCache[common.CreditUsage]
	// teamAppKeys holds every app API key on the team keyed by admin access
	// key, from GET /v1/apps. CreditUsage paces only upstreams whose
	// endpoint key is one of them.
	teamAppKeys *RemoteDataCache[map[string]struct{}]
}

func CreateAlchemyVendor() common.Vendor {
	return &AlchemyVendor{
		cache:       NewRemoteDataCache[map[int64]string]("alchemy"),
		cuCache:     NewRemoteDataCache[alchemyCreditTables]("alchemy-cu"),
		usageCache:  NewRemoteDataCache[common.CreditUsage]("alchemy-usage"),
		teamAppKeys: NewRemoteDataCache[map[string]struct{}]("alchemy-team-apps"),
	}
}

func (v *AlchemyVendor) Name() string {
	return "alchemy"
}

// alchemyCreditTables holds Alchemy's per-method compute-unit (CU) table for
// each upstream architecture: Solana and EVM are priced in separate tables.
type alchemyCreditTables struct {
	evm map[string]int64
	svm map[string]int64
}

func (t alchemyCreditTables) forUpstream(upstream *common.UpstreamConfig) map[string]int64 {
	if upstream != nil && upstream.Type == common.UpstreamTypeSvm {
		return t.svm
	}
	return t.evm
}

// alchemyCreditUnits is the built-in FALLBACK CU table
// (https://www.alchemy.com/docs/reference/compute-unit-costs; EVM 2026-07-10,
// Solana 2026-12-02). At runtime the vendor prefers the live table fetched
// from Alchemy's docs (see creditUnitsTable); this table is used on cold
// start and whenever that fetch fails. Only commonly relayed methods are
// listed; "*" is the modal standard cost for anything unlisted. Values are
// Alchemy CUs, not money.
var alchemyCreditUnits = alchemyCreditTables{
	evm: map[string]int64{
		"*":                         20,
		"eth_blockNumber":           10,
		"eth_call":                  26,
		"eth_chainId":               0,
		"eth_estimateGas":           20,
		"eth_feeHistory":            10,
		"eth_gasPrice":              20,
		"eth_getBalance":            20,
		"eth_getBlockByHash":        20,
		"eth_getBlockByNumber":      20,
		"eth_getBlockReceipts":      20,
		"eth_getCode":               20,
		"eth_getLogs":               60,
		"eth_getStorageAt":          20,
		"eth_getTransactionByHash":  20,
		"eth_getTransactionCount":   20,
		"eth_getTransactionReceipt": 20,
		"eth_maxPriorityFeePerGas":  10,
		"eth_sendRawTransaction":    40,
		"net_version":               0,
		"debug_traceTransaction":    40,
		"trace_block":               20,
	},
	svm: map[string]int64{
		"*":                       20,
		"getAccountInfo":          10,
		"getBalance":              10,
		"getTokenAccountsByOwner": 10,
		"getBlock":                40,
		"getFirstAvailableBlock":  40,
		"getSignaturesForAddress": 40,
		"getTransaction":          40,
	},
}

// DefaultAlchemyCreditUnitsRecheckInterval is how long a fetched CU table is
// treated as fresh before an async refresh is triggered. Alchemy's published
// costs change rarely, so a long interval keeps the docs endpoint essentially
// untouched while still tracking pricing changes without a redeploy.
const DefaultAlchemyCreditUnitsRecheckInterval = 7 * 24 * time.Hour

// alchemyCreditUnitsURL is Alchemy's compute-unit-costs docs page served as
// Markdown (the docs platform returns text/markdown for the `.md` suffix): a
// stable, unauthenticated artifact of the per-method CU table. It is the
// closest thing Alchemy offers to a machine-readable CU API — there is no
// JSON endpoint. Declared as a var so tests can point it at a mock server.
var alchemyCreditUnitsURL = "https://www.alchemy.com/docs/reference/compute-unit-costs.md" // #nosec G101 -- public docs URL, not a credential (gosec matches "Credit" in the name)

// alchemyCreditUnitsSections maps the Markdown H1 sections of
// compute-unit-costs.md whose pipe tables carry the JSON-RPC method costs
// eRPC relays to the architecture they price. Other sections (NFT/Token/Prices
// APIs, per-chain overrides, other chains) are ignored so their method names
// can't shadow these costs.
var alchemyCreditUnitsSections = map[string]common.UpstreamType{
	"EVM: Standard JSON-RPC Methods":    common.UpstreamTypeEvm,
	"Debug API":                         common.UpstreamTypeEvm,
	"Trace API":                         common.UpstreamTypeEvm,
	"Solana: Standard JSON-RPC Methods": common.UpstreamTypeSvm,
	"Solana: DAS APIs (NFT/Token)":      common.UpstreamTypeSvm,
}

// alchemyMethodRe matches a JSON-RPC method name (the first cell of a CU
// table row), rejecting the "Method" header and "---" separator rows.
var alchemyMethodRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]+$`)

// markdownEscapeRe matches a CommonMark backslash escape (a backslash before
// ASCII punctuation). The docs write method names as `eth\_call`.
var markdownEscapeRe = regexp.MustCompile(`\\([!-/:-@\[-` + "`" + `{-~])`)

// CreditUnits implements common.CreditUnitsProvider: Alchemy's CU table for
// the upstream's architecture (live-fetched from the docs, built-in
// fallback), overridable per method via `providers[].settings.creditUnits`.
func (v *AlchemyVendor) CreditUnits(req *common.NormalizedRequest, upstream *common.UpstreamConfig) int64 {
	method, _ := req.Method()
	var override map[string]int64
	if upstream != nil {
		override = upstream.CreditUnits
	}
	return common.ResolveCreditUnits(v.creditUnitsTable(upstream), override, method)
}

// creditUnitsTable returns Alchemy's effective per-method CU table for the
// upstream's architecture: the table fetched from compute-unit-costs.md
// (refreshed roughly weekly) when available, otherwise the built-in
// alchemyCreditUnits fallback. Hot-path safe — a lock-free Lookup plus a
// non-blocking, single-flight async refresh on staleness (see
// remote_cache.go). Cold start and every fetch failure transparently use the
// built-in table.
func (v *AlchemyVendor) creditUnitsTable(upstream *common.UpstreamConfig) map[string]int64 {
	tables := alchemyCreditUnits
	if v != nil && v.cuCache != nil {
		// Pure, lock-free read — the request hot path never triggers I/O. Any
		// snapshot (fresh or stale) is preferred; the refresh is kicked off from
		// the vendor lifecycle (refreshCreditUnitsAsync). Cold cache → built-in.
		if fetched, _ := v.cuCache.Lookup(alchemyCreditUnitsURL, DefaultAlchemyCreditUnitsRecheckInterval); fetched.evm != nil {
			tables = fetched
		}
	}
	return tables.forUpstream(upstream)
}

// refreshCreditUnitsAsync kicks off a non-blocking, single-flight refresh of
// the CU table when the cached snapshot is missing or older than the recheck
// interval. Called from SupportsNetwork / GenerateConfigs — the same
// hot-path-safe lifecycle points that refresh the chain list — so the table
// tracks Alchemy's pricing without a redeploy and without ever fetching from
// the request hot path (see remote_cache.go for the safety rule).
func (v *AlchemyVendor) refreshCreditUnitsAsync(logger *zerolog.Logger) {
	if v == nil || v.cuCache == nil {
		return
	}
	if _, fresh := v.cuCache.Lookup(alchemyCreditUnitsURL, DefaultAlchemyCreditUnitsRecheckInterval); fresh {
		return
	}
	v.cuCache.TriggerAsyncRefresh(logger, alchemyCreditUnitsURL, fetchAlchemyCreditUnits)
}

// fetchAlchemyCreditUnits fetches and parses the CU tables from
// alchemyCreditUnitsURL, each merged over its built-in table so a partial
// parse (or a docs format change) never loses coverage or the "*" fallback.
// Run in the RemoteDataCache refresh goroutine with a self-contained timeout
// ctx.
func fetchAlchemyCreditUnits(ctx context.Context) (alchemyCreditTables, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, alchemyCreditUnitsURL, nil)
	if err != nil {
		return alchemyCreditTables{}, err
	}
	req.Header.Set("Accept", "text/markdown, text/plain")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return alchemyCreditTables{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return alchemyCreditTables{}, fmt.Errorf("alchemy compute-unit-costs returned status %d", resp.StatusCode)
	}

	// The doc is ~70 KB; cap the read so a misbehaving endpoint can't stream
	// unbounded data into memory.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return alchemyCreditTables{}, err
	}

	parsed := parseAlchemyCreditUnits(string(body))
	if len(parsed.evm)+len(parsed.svm) == 0 {
		return alchemyCreditTables{}, fmt.Errorf("alchemy compute-unit-costs: no methods parsed (docs format may have changed)")
	}
	return alchemyCreditTables{
		evm: mergeCreditUnits(alchemyCreditUnits.evm, parsed.evm),
		svm: mergeCreditUnits(alchemyCreditUnits.svm, parsed.svm),
	}, nil
}

// mergeCreditUnits returns base overlaid with fetched: fetched values win,
// and base-only entries (incl. "*") survive.
func mergeCreditUnits(base, fetched map[string]int64) map[string]int64 {
	merged := make(map[string]int64, len(base)+len(fetched))
	for k, cu := range base {
		merged[k] = cu
	}
	for k, cu := range fetched {
		merged[k] = cu
	}
	return merged
}

// parseAlchemyCreditUnits extracts method→CU per architecture from the
// allowlisted sections of the compute-unit-costs Markdown. Each section is a
// GitHub-flavored pipe table `| Method | CU | Throughput CU |`; rows whose CU
// cell is blank or non-numeric (e.g. throughput-only rows) are skipped.
func parseAlchemyCreditUnits(md string) alchemyCreditTables {
	out := alchemyCreditTables{evm: map[string]int64{}, svm: map[string]int64{}}
	var table map[string]int64
	for _, line := range strings.Split(md, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			switch alchemyCreditUnitsSections[strings.TrimSpace(strings.TrimLeft(line, "# "))] {
			case common.UpstreamTypeEvm:
				table = out.evm
			case common.UpstreamTypeSvm:
				table = out.svm
			default:
				table = nil
			}
			continue
		}
		if table == nil || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			continue
		}
		method := markdownEscapeRe.ReplaceAllString(strings.Trim(strings.TrimSpace(cells[0]), "`*"), "$1")
		if !alchemyMethodRe.MatchString(method) {
			continue // header ("Method") / separator ("---") / junk
		}
		cu, err := strconv.ParseInt(strings.TrimSpace(cells[1]), 10, 64)
		if err != nil {
			continue // blank / non-numeric CU cell
		}
		table[method] = cu
	}
	return out
}

// Alchemy's usage data updates every minute; a fresher reading than the
// policy needs only spends the Admin API's per-minute query budget.
const DefaultAlchemyUsageRecheckInterval = 5 * time.Minute

// Declared as vars so tests can point them at a mock server.
var (
	alchemyUsageURL = "https://admin-api.alchemy.com/v1/usage/summary"
	alchemyAppsURL  = "https://admin-api.alchemy.com/v1/apps"
)

// CreditUsage implements common.CreditUsageProvider. Lock-free read of the
// last team usage reading and of the team's app keys; stale or missing ones
// trigger a background refresh. An upstream whose endpoint key is not one of
// the team's apps (another Alchemy team) gets ok=false: its CU bills
// elsewhere and must not be paced against this allowance.
func (v *AlchemyVendor) CreditUsage(logger *zerolog.Logger, upstream *common.UpstreamConfig) (common.CreditUsage, bool) {
	if v == nil || v.usageCache == nil || upstream == nil || upstream.CreditAllowance == nil || upstream.CreditAllowance.ApiKey == "" {
		return common.CreditUsage{}, false
	}
	accessKey := upstream.CreditAllowance.ApiKey
	if !v.teamOwnsEndpoint(logger, accessKey, upstream.Endpoint) {
		return common.CreditUsage{}, false
	}
	usage, fresh := v.usageCache.Lookup(accessKey, DefaultAlchemyUsageRecheckInterval)
	if !fresh {
		v.usageCache.TriggerAsyncRefresh(logger, accessKey, func(ctx context.Context) (common.CreditUsage, error) {
			return fetchAlchemyUsage(ctx, accessKey)
		})
	}
	return usage, !usage.FetchedAt.IsZero()
}

// teamOwnsEndpoint reports whether the endpoint's app key is on the team
// (refreshed hourly). Unknown (list not fetched yet) is false.
func (v *AlchemyVendor) teamOwnsEndpoint(logger *zerolog.Logger, accessKey, endpoint string) bool {
	appKey := alchemyEndpointAppKey(endpoint)
	if appKey == "" {
		return false
	}
	keys, fresh := v.teamAppKeys.Lookup(accessKey, time.Hour)
	if !fresh {
		v.teamAppKeys.TriggerAsyncRefresh(logger, accessKey, func(ctx context.Context) (map[string]struct{}, error) {
			return fetchAlchemyTeamAppKeys(ctx, accessKey)
		})
	}
	_, ok := keys[appKey]
	return ok
}

// alchemyEndpointAppKey is the app API key of an Alchemy RPC URL: the path
// segment after /v2/ in https://eth-mainnet.g.alchemy.com/v2/<key>.
func alchemyEndpointAppKey(endpoint string) string {
	at := -1
	for _, marker := range []string{".alchemy.com/v2/", ".alchemyapi.io/v2/"} {
		if i := strings.Index(endpoint, marker); i >= 0 {
			at = i + len(marker)
			break
		}
	}
	if at < 0 {
		return ""
	}
	key := endpoint[at:]
	if end := strings.IndexAny(key, "/?#"); end >= 0 {
		key = key[:end]
	}
	return key
}

func alchemyAdminGet(ctx context.Context, rawURL, accessKey string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessKey)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("alchemy admin api %s returned status %d", req.URL.Path, resp.StatusCode)
	}
	if err := common.SonicCfg.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("failed to decode alchemy admin api %s response: %w", req.URL.Path, err)
	}
	return nil
}

// fetchAlchemyUsage reads the team's month-to-date CU from GET
// /v1/usage/summary (needs the Usage read permission). Documented shape:
// {"data":{"billingPeriod":{"startTime":<ISO>,"endTime":<ISO>},
// "totals":{"monthToDate":{"amount":"<decimal>","unit":"ALCHEMY_COMPUTE_UNIT"},...},
// "freshness":{"dataThrough":<ISO>,...}}}; dataThrough is the latest time
// the totals include. Without it the reading has no pace, only credits left.
func fetchAlchemyUsage(ctx context.Context, accessKey string) (common.CreditUsage, error) {
	var body struct {
		Data *struct {
			BillingPeriod struct {
				StartTime time.Time `json:"startTime"`
				EndTime   time.Time `json:"endTime"`
			} `json:"billingPeriod"`
			Totals struct {
				MonthToDate struct {
					Amount string `json:"amount"`
					Unit   string `json:"unit"`
				} `json:"monthToDate"`
			} `json:"totals"`
			Freshness struct {
				DataThrough time.Time `json:"dataThrough"`
			} `json:"freshness"`
		} `json:"data"`
	}
	if err := alchemyAdminGet(ctx, alchemyUsageURL, accessKey, &body); err != nil {
		return common.CreditUsage{}, err
	}
	if body.Data == nil || body.Data.BillingPeriod.StartTime.IsZero() || !body.Data.BillingPeriod.EndTime.After(body.Data.BillingPeriod.StartTime) {
		return common.CreditUsage{}, fmt.Errorf("alchemy usage: no billing period in response")
	}
	mtd := body.Data.Totals.MonthToDate
	if mtd.Unit != "ALCHEMY_COMPUTE_UNIT" {
		return common.CreditUsage{}, fmt.Errorf("alchemy usage: monthToDate unit %q is not ALCHEMY_COMPUTE_UNIT", mtd.Unit)
	}
	used, err := strconv.ParseFloat(mtd.Amount, 64)
	if err != nil || used < 0 {
		return common.CreditUsage{}, fmt.Errorf("alchemy usage: monthToDate amount %q is not a CU count", mtd.Amount)
	}
	return common.CreditUsage{
		Used:           int64(used),
		PeriodStart:    body.Data.BillingPeriod.StartTime,
		PeriodEnd:      body.Data.BillingPeriod.EndTime,
		FetchedAt:      time.Now(),
		CountedThrough: body.Data.Freshness.DataThrough,
	}, nil
}

// fetchAlchemyTeamAppKeys pages GET /v1/apps (needs the App Management read
// permission) and returns every app API key on the team.
func fetchAlchemyTeamAppKeys(ctx context.Context, accessKey string) (map[string]struct{}, error) {
	keys := map[string]struct{}{}
	cursor := ""
	for {
		q := url.Values{"limit": {"25"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var body struct {
			Data *struct {
				Apps []struct {
					ApiKey string `json:"apiKey"`
				} `json:"apps"`
				Cursor string `json:"cursor"`
			} `json:"data"`
		}
		if err := alchemyAdminGet(ctx, alchemyAppsURL+"?"+q.Encode(), accessKey, &body); err != nil {
			return nil, err
		}
		if body.Data == nil {
			return nil, fmt.Errorf("alchemy apps: no data in response")
		}
		for _, app := range body.Data.Apps {
			if app.ApiKey != "" {
				keys[app.ApiKey] = struct{}{}
			}
		}
		if body.Data.Cursor == "" {
			return keys, nil
		}
		cursor = body.Data.Cursor
	}
}

func (v *AlchemyVendor) SupportsNetwork(ctx context.Context, logger *zerolog.Logger, settings common.VendorSettings, networkId string) (bool, error) {
	if !strings.HasPrefix(networkId, "evm:") {
		return false, nil
	}
	// Refresh the CU table off the hot path, alongside chain-list discovery.
	v.refreshCreditUnitsAsync(logger)

	chainID, err := strconv.ParseInt(strings.TrimPrefix(networkId, "evm:"), 10, 64)
	if err != nil {
		return false, err
	}

	apiUrl, ok := settings["chainsUrl"].(string)
	if !ok || apiUrl == "" {
		apiUrl = alchemyApiUrl
	}

	if err = validateChainsURL(apiUrl); err != nil {
		return false, err
	}

	recheckInterval, ok := settings["recheckInterval"].(time.Duration)
	if !ok {
		recheckInterval = DefaultAlchemyRecheckInterval
	}

	networks := v.resolveNetworks(logger, apiUrl, recheckInterval)
	_, exists := networks[chainID]
	return exists, nil
}

func (v *AlchemyVendor) GenerateConfigs(ctx context.Context, logger *zerolog.Logger, upstream *common.UpstreamConfig, settings common.VendorSettings) ([]*common.UpstreamConfig, error) {
	if upstream.JsonRpc == nil {
		upstream.JsonRpc = &common.JsonRpcUpstreamConfig{}
	}
	// Fetch the live CU table once per upstream at bootstrap (off the hot
	// path); CreditUnits then reads it lock-free with a built-in fallback.
	v.refreshCreditUnitsAsync(logger)

	if upstream.Endpoint == "" {
		apiKey, ok := settings["apiKey"].(string)
		if !ok || apiKey == "" {
			return nil, fmt.Errorf("apiKey is required in alchemy settings")
		}

		if upstream.Evm == nil {
			return nil, fmt.Errorf("alchemy vendor requires upstream.evm to be defined")
		}

		chainID := upstream.Evm.ChainId
		if chainID == 0 {
			return nil, fmt.Errorf("alchemy vendor requires upstream.evm.chainId to be defined")
		}

		apiUrl, ok := settings["chainsUrl"].(string)
		if !ok || apiUrl == "" {
			apiUrl = alchemyApiUrl
		}

		if err := validateChainsURL(apiUrl); err != nil {
			return nil, err
		}

		recheckInterval, ok := settings["recheckInterval"].(time.Duration)
		if !ok {
			recheckInterval = DefaultAlchemyRecheckInterval
		}

		networks := v.resolveNetworks(logger, apiUrl, recheckInterval)

		subdomain, ok := networks[chainID]
		if !ok {
			return nil, fmt.Errorf("unsupported network chain ID for Alchemy: %d", chainID)
		}

		alchemyURL := fmt.Sprintf("https://%s.g.alchemy.com/v2/%s", subdomain, apiKey)
		parsedURL, err := url.Parse(alchemyURL)
		if err != nil {
			return nil, err
		}

		upstream.Endpoint = parsedURL.String()
		upstream.Type = common.UpstreamTypeEvm
	}

	upstream.VendorName = v.Name()

	// upstream.Evm is nil for a non-EVM upstream. Alchemy sells Solana endpoints,
	// so a user-supplied `https://solana-mainnet.g.alchemy.com/v2/KEY` with
	// `type: svm` reaches here having skipped the endpoint-derivation branch
	// above (which is the only thing that requires Evm). zerolog evaluates its
	// arguments eagerly, so an unguarded deref panicked at ANY log level.
	logEvt := logger.Debug()
	if upstream.Evm != nil {
		logEvt = logEvt.Int64("chainId", upstream.Evm.ChainId)
	}
	logEvt.Interface("upstream", upstream).Interface("settings", map[string]interface{}{
		"recheckInterval": settings["recheckInterval"],
	}).Msg("generated upstream from alchemy provider")

	return []*common.UpstreamConfig{upstream}, nil
}

func (v *AlchemyVendor) GetVendorSpecificErrorIfAny(req *common.NormalizedRequest, resp *http.Response, jrr interface{}, details map[string]interface{}) error {
	bodyMap, ok := jrr.(*common.JsonRpcResponse)
	if !ok || bodyMap == nil || bodyMap.Error == nil {
		return nil
	}

	err := bodyMap.Error
	if code := err.Code; code != 0 {
		msg := err.Message
		if err.Data != "" {
			details["data"] = err.Data
		}

		if code == -32600 && (strings.Contains(msg, "be authenticated") || strings.Contains(msg, "access key")) {
			return common.NewErrEndpointUnauthorized(
				common.NewErrJsonRpcExceptionInternal(
					code,
					common.JsonRpcErrorUnauthorized,
					msg,
					nil,
					details,
				),
			)
		} else if code == -32011 &&
			resp != nil &&
			resp.StatusCode == http.StatusOK &&
			strings.Contains(strings.ToLower(msg), "request limit reached") {
			// Observed signature on Alchemy (e.g. eth_getLogs with an unknown
			// blockHash): HTTP 200 with JSON-RPC -32011 "request limit reached".
			// Leave HTTP 429 responses to the generic capacity-exceeded normalizer,
			// and classify this HTTP 200 signature as a retryable server-side
			// exception so eRPC tries other upstreams without surfacing HTTP 429
			// (-32005). See docs/pages/reference/errors.mdx.
			return common.NewErrEndpointServerSideException(
				common.NewErrJsonRpcExceptionInternal(
					code,
					common.JsonRpcErrorServerSideException,
					msg,
					nil,
					details,
				),
				nil,
				resp.StatusCode,
			)
		} else if code >= -32099 && code <= -32599 || code >= -32603 && code <= -32699 || code >= -32701 && code <= -32768 {
			// For invalid request errors (codes above), there is a high chance that the error is due to a mistake that the user
			// has done, and retrying another upstream would not help.
			// Ref: https://docs.alchemy.com/reference/error-reference#json-rpc-error-codes
			return common.NewErrEndpointClientSideException(
				common.NewErrJsonRpcExceptionInternal(
					code,
					common.JsonRpcErrorClientSideException,
					msg,
					nil,
					details,
				),
			).WithRetryableTowardNetwork(false)
		} else if code == 3 {
			// Alchemy uses code 3 both for EVM execution errors (reverts) and for
			// data-availability errors such as "Unknown block" on near-tip reads.
			// The latter is missing data that another upstream may have, so it must
			// remain retryable toward the network instead of being classified as a
			// deterministic revert.
			if archEvm.IsMissingDataError(err) {
				return common.NewErrEndpointMissingData(
					common.NewErrJsonRpcExceptionInternal(
						code,
						common.JsonRpcErrorMissingData,
						msg,
						nil,
						details,
					),
					req.LastUpstream(),
				)
			}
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

func (v *AlchemyVendor) OwnsUpstream(ups *common.UpstreamConfig) bool {
	if strings.HasPrefix(ups.Endpoint, "alchemy://") || strings.HasPrefix(ups.Endpoint, "evm+alchemy://") {
		return true
	}

	if ups.VendorName == v.Name() {
		return true
	}

	return strings.Contains(ups.Endpoint, ".alchemy.com") || strings.Contains(ups.Endpoint, ".alchemyapi.io")
}

// resolveNetworks returns the cached network map for apiUrl, or the
// built-in static map if no remote data has been fetched yet. Always
// non-blocking: lock-free Lookup, async refresh on staleness, never holds
// a mutex during HTTP. See remote_cache.go for the safety rule.
func (v *AlchemyVendor) resolveNetworks(logger *zerolog.Logger, apiUrl string, recheckInterval time.Duration) map[int64]string {
	networks, fresh := v.cache.Lookup(apiUrl, recheckInterval)
	if !fresh {
		v.cache.TriggerAsyncRefresh(logger, apiUrl, func(ctx context.Context) (map[int64]string, error) {
			return v.fetchAlchemyNetworks(ctx, apiUrl)
		})
	}
	if networks == nil {
		// Cold start: built-in fallback while async refresh is in flight.
		return defaultAlchemyNetworkSubdomains
	}
	return networks
}

func (v *AlchemyVendor) fetchAlchemyNetworks(ctx context.Context, apiUrl string) (map[int64]string, error) {
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, "GET", apiUrl, nil)
	if err != nil {
		return nil, err
	}

	var httpClient = &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("Alchemy API returned non-200 code: %d", resp.StatusCode)
	}

	var apiResp alchemyNetworkConfigResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("failed to parse Alchemy API data: %w", err)
	}

	newData := make(map[int64]string)
	for _, network := range apiResp.Result.Data {
		if network.KebabCaseID != "" && network.NetworkChainID != 0 {
			newData[network.NetworkChainID] = network.KebabCaseID
		}
	}

	// Merge with defaults, API data takes precedence
	for chainID, subdomain := range defaultAlchemyNetworkSubdomains {
		if _, exists := newData[chainID]; !exists {
			newData[chainID] = subdomain
		}
	}
	for chainID := range alchemyCollidingChainIds {
		delete(newData, chainID)
	}

	return newData, nil
}
