package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/thirdparty"
	"github.com/erpc/erpc/util"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRealHttpBootstrapRegistry(t *testing.T, endpoint string, chainId int64) (*UpstreamsRegistry, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	logger := zerolog.Nop()
	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: "memory",
			Memory: &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"},
		},
	})
	require.NoError(t, err)

	rlr, err := NewRateLimitersRegistry(ctx, &common.RateLimiterConfig{}, &logger)
	require.NoError(t, err)

	vr := thirdparty.NewVendorsRegistry()
	pr, err := thirdparty.NewProvidersRegistry(&logger, vr, nil, nil)
	require.NoError(t, err)

	mt := health.NewTracker(&logger, "test", time.Minute)
	reg := NewUpstreamsRegistry(
		ctx,
		&logger,
		"test",
		[]*common.UpstreamConfig{
			{
				Id:       "test-http-upstream",
				Type:     common.UpstreamTypeEvm,
				Endpoint: endpoint,
				Evm: &common.EvmUpstreamConfig{
					ChainId: chainId,
				},
			},
		},
		ssr,
		rlr,
		vr,
		pr,
		nil,
		mt,
		nil,
	)
	// Speed up retries for test determinism while exercising the real Initializer.
	reg.initializer = util.NewInitializer(ctx, &logger, &util.InitializerConfig{
		TaskTimeout:   5 * time.Second,
		AutoRetry:     true,
		RetryFactor:   1.2,
		RetryMinDelay: 15 * time.Millisecond,
		RetryMaxDelay: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = reg.initializer.Stop(nil) })
	return reg, cancel
}

func TestUpstreamBootstrap_SustainedUnauthorizedBecomesFatal(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer srv.Close()

	reg, _ := newRealHttpBootstrapRegistry(t, srv.URL, 1)
	reg.Bootstrap(t.Context())

	require.Eventually(t, func() bool {
		return reg.initializer.State() == util.StateFatal
	}, 3*time.Second, 10*time.Millisecond, "sustained 401 on eth_chainId must mark upstream bootstrap task fatal")

	hitsAtFatal := hits.Load()
	assert.Equal(t, int32(permanentChainIdFailureThreshold), hitsAtFatal)

	// Confirm the auto-retry loop stopped and no further HTTP requests are sent.
	time.Sleep(120 * time.Millisecond)
	assert.Equal(t, hitsAtFatal, hits.Load(), "fatal unauthorized upstream must not keep sending eth_chainId probes")
}

func TestUpstreamBootstrap_SustainedBillingIssueBecomesFatal(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = w.Write([]byte(`{"error":"account billing suspended"}`))
	}))
	defer srv.Close()

	reg, _ := newRealHttpBootstrapRegistry(t, srv.URL, 1)
	reg.Bootstrap(t.Context())

	require.Eventually(t, func() bool {
		return reg.initializer.State() == util.StateFatal
	}, 3*time.Second, 10*time.Millisecond, "sustained 402 on eth_chainId must mark upstream bootstrap task fatal")

	hitsAtFatal := hits.Load()
	assert.Equal(t, int32(permanentChainIdFailureThreshold), hitsAtFatal)

	time.Sleep(120 * time.Millisecond)
	assert.Equal(t, hitsAtFatal, hits.Load(), "fatal billing-issue upstream must not keep sending eth_chainId probes")
}

func TestUpstreamBootstrap_TransientUnauthorizedRecovers(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n < permanentChainIdFailureThreshold {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"transient auth gateway restart"}`))
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		result := any("0x1")
		if req.Method == "eth_syncing" {
			result = false
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}))
	defer srv.Close()

	reg, _ := newRealHttpBootstrapRegistry(t, srv.URL, 1)
	reg.Bootstrap(t.Context())

	require.Eventually(t, func() bool {
		return reg.initializer.State() == util.StateReady
	}, 3*time.Second, 10*time.Millisecond, "transient 401 blip below threshold must recover when endpoint returns 200")

	assert.Len(t, reg.GetNetworkUpstreams(t.Context(), "evm:1"), 1)
}
