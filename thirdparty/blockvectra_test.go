package thirdparty

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	archEvm "github.com/erpc/erpc/architecture/evm"
	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockVectraVendor_Name(t *testing.T) {
	assert.Equal(t, "blockvectra", CreateBlockVectraVendor().Name())
}

// blockvectraOfflineURL refuses connections instantly so async refreshes never leave the machine.
const blockvectraOfflineURL = "http://127.0.0.1:1/blockvectra-offline"

func swapBlockVectraChainsURL(t *testing.T, newURL string) string {
	t.Helper()
	prev := blockvectraChainsURL
	blockvectraChainsURL = newURL
	return prev
}

func TestBlockVectraVendor_SupportsNetwork(t *testing.T) {
	offline := common.VendorSettings{"chainsUrl": blockvectraOfflineURL}
	svtCheckSupports(t, CreateBlockVectraVendor(), offline, []svtSupportCase{
		{"evm:1", true, false},
		{"evm:56", true, false},
		{"evm:4663", true, false},
		{"evm:8453", true, false},
		{"evm:42161", true, false},
		{"solana:mainnet", false, false},
		{"evm:abc", false, true},
	})

	// Non-fallback chain returns ErrRemoteCacheCold on cold start so eRPC retries once catalog loads.
	ok, err := svtSupports(t, CreateBlockVectraVendor(), offline, "evm:999999999")
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrRemoteCacheCold)

	assert.Equal(t, "https://api.blockvectra.com/v1/chains", blockvectraChainsURL)
	assert.Equal(t, 24*time.Hour, DefaultBlockVectraRecheckInterval)
	prev := swapBlockVectraChainsURL(t, blockvectraOfflineURL)
	defer swapBlockVectraChainsURL(t, prev)
	ok, err = svtSupports(t, CreateBlockVectraVendor(), common.VendorSettings{}, "evm:8453")
	require.NoError(t, err)
	assert.True(t, ok, "empty settings use blockvectraChainsURL with the built-in fallback")
}

func TestBlockVectraVendor_FetchedListReplacesFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"chains":[
			{"chain":"eth_mainnet","protocol":"evm","chain_id":1,"jsonrpc":true},
			{"chain":"custom_l2_mainnet","protocol":"evm","chain_id":424242,"jsonrpc":true},
			{"chain":"solana_mainnet","protocol":"solana","chain_id":null,"jsonrpc":true}
		]}`))
	}))
	defer srv.Close()

	v := CreateBlockVectraVendor().(*BlockVectraVendor)
	settings := common.VendorSettings{"chainsUrl": srv.URL, "recheckInterval": 24 * time.Hour}

	// First call for a non-fallback chain returns ErrRemoteCacheCold and triggers the async fetch.
	ok, err := svtSupports(t, v, settings, "evm:424242")
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrRemoteCacheCold)

	require.Eventually(t, func() bool {
		ok, err := svtSupports(t, v, settings, "evm:424242")
		return err == nil && ok
	}, 5*time.Second, 50*time.Millisecond, "a chain the fallback lacks appears after a fetch")

	// Fetched list replaces the fallback: a fallback chain it omits is no longer claimed.
	ok, err = svtSupports(t, v, settings, "evm:56")
	require.NoError(t, err)
	assert.False(t, ok)
	waitRefreshesIdle(t, v.cache)
	assert.Equal(t, int32(1), hits.Load(), "a fresh list is not refetched")

	// GenerateConfigs resolves the fetched slug for the newly discovered chain.
	logger := zerolog.Nop()
	ups := svtEvm(424242)
	cfgs, err := v.GenerateConfigs(context.Background(), &logger, ups, common.VendorSettings{
		"apiKey":          "bv_live_test",
		"chainsUrl":       srv.URL,
		"recheckInterval": 24 * time.Hour,
	})
	require.NoError(t, err)
	require.Len(t, cfgs, 1)
	assert.Equal(t, "https://api.blockvectra.com/v1/custom_l2_mainnet/bv_live_test", cfgs[0].Endpoint)
	assert.Equal(t, common.UpstreamTypeEvm, cfgs[0].Type)

	// recheckInterval makes a stale list refetch.
	stale := common.VendorSettings{"chainsUrl": srv.URL, "recheckInterval": time.Nanosecond}
	_, err = svtSupports(t, v, stale, "evm:1")
	require.NoError(t, err)
	waitRefreshesIdle(t, v.cache)
	assert.Equal(t, int32(2), hits.Load())
}

func TestBlockVectraVendor_FetchErrorKeepsFallback(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
	}{
		{"server error", http.StatusInternalServerError, `{"chains":[{"chain":"eth_mainnet","protocol":"evm","chain_id":1,"jsonrpc":true}]}`},
		{"malformed json", http.StatusOK, `{"chains":[`},
		{"unknown shape", http.StatusOK, `{"data":[]}`},
		{"empty list", http.StatusOK, `{"chains":[]}`},
		{"only non-evm entries", http.StatusOK, `{"chains":[{"chain":"solana_mainnet","protocol":"solana","chain_id":null,"jsonrpc":true}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newJSONServer(t, c.status, c.body)
			v := CreateBlockVectraVendor().(*BlockVectraVendor)
			logs := &syncLog{}
			logger := zerolog.New(logs)
			settings := common.VendorSettings{"chainsUrl": srv.URL, "recheckInterval": time.Hour}

			ok, err := v.SupportsNetwork(context.Background(), &logger, settings, "evm:1")
			require.NoError(t, err)
			assert.True(t, ok)
			waitRefreshesIdle(t, v.cache)

			ok, err = v.SupportsNetwork(context.Background(), &logger, settings, "evm:1")
			require.NoError(t, err)
			assert.True(t, ok)

			ok, err = v.SupportsNetwork(context.Background(), &logger, settings, "evm:424242")
			assert.False(t, ok)
			assert.ErrorIs(t, err, ErrRemoteCacheCold)

			assert.Contains(t, logs.String(), `"level":"warn"`)
			assert.Contains(t, logs.String(), `"vendor":"blockvectra"`)
		})
	}
}

func TestBlockVectraVendor_ChainsUrlSetting_InvalidURLReturnsError(t *testing.T) {
	for _, badURL := range []string{"not-a-url", "ftp://host", "://missing-scheme"} {
		_, err := svtSupports(t, CreateBlockVectraVendor(), common.VendorSettings{"chainsUrl": badURL}, "evm:1")
		require.Errorf(t, err, "malformed chainsUrl %q should return an error", badURL)
		assert.Contains(t, err.Error(), "invalid chainsUrl")
	}
}

func TestBlockVectraVendor_FetchBlockVectraChains(t *testing.T) {
	v := CreateBlockVectraVendor().(*BlockVectraVendor)
	logger := zerolog.Nop()
	ctx := context.Background()

	t.Run("filters evm jsonrpc entries and skips unreadable ones", func(t *testing.T) {
		srv := newJSONServer(t, http.StatusOK, `{"chains":[
			{"chain":"eth_mainnet","protocol":"evm","chain_id":1,"jsonrpc":true},
			{"chain":"bsc_mainnet","protocol":"evm","chain_id":56,"jsonrpc":true},
			{"chain":"solana_mainnet","protocol":"solana","chain_id":null,"jsonrpc":true},
			{"chain":"no_rpc_mainnet","protocol":"evm","chain_id":777,"jsonrpc":false},
			{"chain":"bad/slug","protocol":"evm","chain_id":888,"jsonrpc":true},
			{"chain":"zero_id","protocol":"evm","chain_id":0,"jsonrpc":true},
			"not an object"
		]}`)
		got, err := v.fetchBlockVectraChains(ctx, &logger, srv.URL)
		require.NoError(t, err)
		assert.Equal(t, map[int64]string{
			1:  "eth_mainnet",
			56: "bsc_mainnet",
		}, got)
	})

	t.Run("non-2xx status", func(t *testing.T) {
		srv := newJSONServer(t, http.StatusServiceUnavailable, `{}`)
		_, err := v.fetchBlockVectraChains(ctx, &logger, srv.URL)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-2xx code: 503")
	})

	t.Run("connection refused", func(t *testing.T) {
		_, err := v.fetchBlockVectraChains(ctx, &logger, blockvectraOfflineURL)
		assert.Error(t, err)
	})
}

func TestBlockVectraVendor_GenerateConfigs(t *testing.T) {
	settings := common.VendorSettings{
		"apiKey":    "bv_live_key",
		"chainsUrl": blockvectraOfflineURL,
	}
	svtCheckGenErrors(t, CreateBlockVectraVendor, []svtErrCase{
		{"missing apiKey", svtEvm(1), common.VendorSettings{"chainsUrl": blockvectraOfflineURL}, "apiKey is required in blockvectra settings"},
		{"nil evm", &common.UpstreamConfig{}, settings, "blockvectra vendor requires upstream.evm.chainId to be defined"},
		{"zero chain", svtEvm(0), settings, "blockvectra vendor requires upstream.evm.chainId to be defined"},
		{"cold unknown chain", svtEvm(999999999), settings, ErrRemoteCacheCold.Error()},
	})

	svtCheckURLs(t, CreateBlockVectraVendor, settings, map[int64]string{
		1:     "https://api.blockvectra.com/v1/eth_mainnet/bv_live_key",
		10:    "https://api.blockvectra.com/v1/op_mainnet/bv_live_key",
		56:    "https://api.blockvectra.com/v1/bsc_mainnet/bv_live_key",
		4663:  "https://api.blockvectra.com/v1/robinhood_mainnet/bv_live_key",
		8453:  "https://api.blockvectra.com/v1/base_mainnet/bv_live_key",
		42161: "https://api.blockvectra.com/v1/arb_mainnet/bv_live_key",
	})
	svtCheckURLs(t, CreateBlockVectraVendor, common.VendorSettings{
		"apiKey":    "a/b",
		"chainsUrl": blockvectraOfflineURL,
	}, map[int64]string{
		1: "https://api.blockvectra.com/v1/eth_mainnet/a%2Fb",
	})
	svtCheckPreset(t, CreateBlockVectraVendor(), "https://api.blockvectra.com/v1/eth_mainnet/own")
}

func TestBlockVectraVendor_GetVendorSpecificErrorIfAny(t *testing.T) {
	v := CreateBlockVectraVendor()

	t.Run("state_window maps to MissingData", func(t *testing.T) {
		err, _ := vendorErr(t, v, "eth_getBalance", http.StatusOK, -32011, "state_window", "")
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointMissingData), "got %v", err)
	})

	t.Run("logs_range_too_large maps to RequestTooLarge", func(t *testing.T) {
		err, _ := vendorErr(t, v, "eth_getLogs", http.StatusOK, -32602, "logs_range_too_large: max 1000 blocks", "")
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointRequestTooLarge), "got %v", err)
	})

	t.Run("standard errors defer to generic normalizer", func(t *testing.T) {
		err, _ := vendorErr(t, v, "eth_call", http.StatusTooManyRequests, -32005, "rate limit exceeded", "")
		assert.NoError(t, err)

		cases := []struct {
			name   string
			status int
			body   string
			want   common.ErrorCode
		}{
			{"invalid api key", http.StatusUnauthorized,
				`{"jsonrpc":"2.0","id":null,"error":{"code":-32024,"message":"invalid API key"}}`,
				common.ErrCodeEndpointUnauthorized},
			{"insufficient balance", http.StatusPaymentRequired,
				`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"insufficient balance"}}`,
				common.ErrCodeEndpointBillingIssue},
			{"rate limited", http.StatusTooManyRequests,
				`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"rate limit exceeded"}}`,
				common.ErrCodeEndpointCapacityExceeded},
			{"method not public", http.StatusOK,
				`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"method_not_public"}}`,
				common.ErrCodeEndpointUnsupported},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				jr := &common.JsonRpcResponse{}
				require.NoError(t, jr.ParseFromStream(nil, strings.NewReader(tc.body), len(tc.body)))
				err := archEvm.ExtractJsonRpcError(&http.Response{StatusCode: tc.status, Header: http.Header{}}, nil, jr, nil)
				require.Error(t, err)
				assert.True(t, common.HasErrorCode(err, tc.want), "want %s, got %v", tc.want, err)
			})
		}
	})
}

func TestBlockVectraVendor_OwnsUpstream(t *testing.T) {
	svtAssertOwns(t, CreateBlockVectraVendor(), map[string]bool{
		"blockvectra://bv_live_key":                              true,
		"evm+blockvectra://bv_live_key":                          true,
		"https://api.blockvectra.com/v1/eth_mainnet/bv_live_key": true,
		"https://api.blockvectra.com/v1/bsc_mainnet":             true,
		"https://api.blockvectra.example/v1/eth":                 false,
		"https://rpc.ankr.com/eth/key":                           false,
	})

	v := NewVendorsRegistry().LookupByUpstream(&common.UpstreamConfig{Endpoint: "https://api.blockvectra.com/v1/eth_mainnet/bv_live_key"})
	require.NotNil(t, v)
	assert.Equal(t, "blockvectra", v.Name())
}
