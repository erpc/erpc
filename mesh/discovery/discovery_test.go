package discovery

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStaticDiscoverer(t *testing.T) {
	d := NewStaticDiscoverer([]Peer{
		{ID: "pod-b", Addr: "10.0.0.2:4090", Region: "us-east-1"},
		{ID: "pod-a", Addr: "10.0.0.1:4090", Region: "us-east-1"},
		{ID: "pod-a", Addr: "10.0.0.1:4090", Region: "us-east-1"}, // duplicate
	})
	defer d.Close()

	peers := d.Peers()
	require.Len(t, peers, 2)
	require.Equal(t, "pod-a", peers[0].ID)
	require.Equal(t, "pod-b", peers[1].ID)

	ch, unsub := d.Subscribe()
	defer unsub()
	select {
	case snap := <-ch:
		require.Len(t, snap, 2)
	case <-time.After(time.Second):
		t.Fatal("expected initial snapshot")
	}

	d.Update([]Peer{{ID: "pod-c", Addr: "10.0.0.3:4090", Region: "eu-central-1"}})
	select {
	case snap := <-ch:
		require.Len(t, snap, 1)
		require.Equal(t, "pod-c", snap[0].ID)
		require.Equal(t, "eu-central-1", snap[0].Region)
	case <-time.After(time.Second):
		t.Fatal("expected updated snapshot")
	}

	// Concurrent Update + Subscribe must never deadlock on the 1-slot initial snapshot channel.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				if i%2 == 0 {
					d.Update([]Peer{{ID: "pod-a", Addr: "10.0.0.1:4090"}})
				} else {
					d.Update([]Peer{{ID: "pod-b", Addr: "10.0.0.2:4090"}})
				}
			}
		}
	}()
	for i := 0; i < 100; i++ {
		subCh, unsubFn := d.Subscribe()
		select {
		case <-subCh:
		case <-time.After(time.Second):
			close(stop)
			wg.Wait()
			t.Fatal("Subscribe did not seed snapshot")
		}
		unsubFn()
	}
	close(stop)
	wg.Wait()
}

type fakeDNSResolver struct {
	ips  []net.IPAddr
	srvs []*net.SRV
}

func (f *fakeDNSResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	return f.ips, nil
}

func (f *fakeDNSResolver) LookupSRV(_ context.Context, _, _, _ string) (string, []*net.SRV, error) {
	return "", f.srvs, nil
}

func TestDNSDiscoverer_AAndSRV(t *testing.T) {
	ctx := context.Background()

	// A/AAAA lookup
	dA, err := NewDNSDiscoverer(DNSOptions{
		Hostname:        "erpc.internal",
		Port:            4090,
		RecordType:      "a",
		Region:          "us-west-2",
		RefreshInterval: 50 * time.Millisecond,
		Resolver: &fakeDNSResolver{
			ips: []net.IPAddr{
				{IP: net.ParseIP("10.0.1.10")},
				{IP: net.ParseIP("10.0.1.11")},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, dA.Start(ctx))
	defer dA.Close()

	peers := dA.Peers()
	require.Len(t, peers, 2)
	require.Equal(t, "10.0.1.10:4090", peers[0].Addr)
	require.Equal(t, "us-west-2", peers[0].Region)

	// SRV lookup
	dSRV, err := NewDNSDiscoverer(DNSOptions{
		Hostname:        "_mesh._tcp.erpc.internal",
		RecordType:      "srv",
		RefreshInterval: 50 * time.Millisecond,
		Resolver: &fakeDNSResolver{
			srvs: []*net.SRV{
				{Target: "pod-1.erpc.internal.", Port: 4091},
				{Target: "pod-2.erpc.internal.", Port: 4092},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, dSRV.Start(ctx))
	defer dSRV.Close()

	peers = dSRV.Peers()
	require.Len(t, peers, 2)
	require.Equal(t, "pod-1.erpc.internal:4091", peers[0].Addr)
	require.Equal(t, "pod-2.erpc.internal:4092", peers[1].Addr)
}

func TestKubernetesDiscoverer_EndpointSlices(t *testing.T) {
	readyTrue := true
	readyFalse := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer test-sa-token", r.Header.Get("Authorization"))
		require.Equal(t, "/apis/discovery.k8s.io/v1/namespaces/erpc-ns/endpointslices", r.URL.Path)
		require.Equal(t, "kubernetes.io/service-name=erpc-headless", r.URL.Query().Get("labelSelector"))

		resp := k8sEndpointSliceList{
			Items: []k8sEndpointSlice{
				{
					Ports: []k8sEndpointPort{
						{Name: "http", Port: 4000},
						{Name: "mesh", Port: 4090},
					},
					Endpoints: []k8sEndpoint{
						{
							Addresses:  []string{"10.1.0.10"},
							Conditions: &k8sEndpointConditions{Ready: &readyTrue},
							Zone:       "us-east-1a",
							TargetRef:  &k8sEndpointTargetRef{Name: "erpc-0"},
						},
						{
							Addresses:  []string{"10.1.0.11"},
							Conditions: &k8sEndpointConditions{Ready: &readyFalse},
							Zone:       "us-east-1b",
							TargetRef:  &k8sEndpointTargetRef{Name: "erpc-1"},
						},
						{
							Addresses:  []string{"10.1.0.12"},
							Conditions: &k8sEndpointConditions{Ready: &readyTrue},
							Zone:       "us-east-1c",
							TargetRef:  &k8sEndpointTargetRef{Name: "erpc-2"},
						},
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	k, err := NewKubernetesDiscoverer(KubernetesOptions{
		APIServer:       srv.URL,
		Namespace:       "erpc-ns",
		Service:         "erpc-headless",
		PortName:        "mesh",
		Region:          "us-east-1",
		Token:           "test-sa-token",
		HTTPClient:      srv.Client(),
		RefreshInterval: 50 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, k.Start(context.Background()))
	defer k.Close()

	peers := k.Peers()
	require.Len(t, peers, 2)
	require.Equal(t, "erpc-0", peers[0].ID)
	require.Equal(t, "10.1.0.10:4090", peers[0].Addr)
	require.Equal(t, "us-east-1a", peers[0].Zone)
	require.Equal(t, "erpc-2", peers[1].ID)
	require.Equal(t, "10.1.0.12:4090", peers[1].Addr)
	require.Equal(t, "us-east-1c", peers[1].Zone)
}

func TestKubernetesDiscoverer_TokenRotation(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token-v1\n"), 0o600))

	var lastAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	k, err := NewKubernetesDiscoverer(KubernetesOptions{
		APIServer:       srv.URL,
		Namespace:       "erpc-ns",
		Service:         "erpc-headless",
		TokenPath:       tokenFile,
		HTTPClient:      srv.Client(),
		RefreshInterval: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, k.Start(context.Background()))
	defer k.Close()

	require.Eventually(t, func() bool {
		v, _ := lastAuth.Load().(string)
		return v == "Bearer token-v1"
	}, time.Second, 10*time.Millisecond)

	// Rotate the mounted projected service-account token file and verify refresh picks it up.
	require.NoError(t, os.WriteFile(tokenFile, []byte("token-v2\n"), 0o600))
	require.Eventually(t, func() bool {
		v, _ := lastAuth.Load().(string)
		return v == "Bearer token-v2"
	}, time.Second, 10*time.Millisecond)
}

func TestKubernetesDiscoverer_SkipsSliceWhenNamedPortMissing(t *testing.T) {
	readyTrue := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := k8sEndpointSliceList{
			Items: []k8sEndpointSlice{{
				// Slice advertises ONLY an unrelated "http" listener, NOT "mesh".
				Ports: []k8sEndpointPort{{Name: "http", Port: 4000}},
				Endpoints: []k8sEndpoint{{
					Addresses:  []string{"10.2.0.10"},
					Conditions: &k8sEndpointConditions{Ready: &readyTrue},
					TargetRef:  &k8sEndpointTargetRef{Name: "erpc-0"},
				}},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	// With PortName="mesh" and no explicit numeric fallback (Port=0), the slice
	// MUST be skipped rather than probing unrelated port 4000 with mesh credentials.
	kSkip, err := NewKubernetesDiscoverer(KubernetesOptions{
		APIServer:       srv.URL,
		Namespace:       "erpc-ns",
		Service:         "erpc-headless",
		PortName:        "mesh",
		Token:           "secret-token",
		HTTPClient:      srv.Client(),
		RefreshInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, kSkip.Start(context.Background()))
	defer kSkip.Close()
	require.Empty(t, kSkip.Peers(), "missing named mesh port without numeric fallback must skip slice")

	// When an explicit numeric fallback Port=4090 is configured, it is still honored.
	kFallback, err := NewKubernetesDiscoverer(KubernetesOptions{
		APIServer:       srv.URL,
		Namespace:       "erpc-ns",
		Service:         "erpc-headless",
		PortName:        "mesh",
		Port:            4090,
		Token:           "secret-token",
		HTTPClient:      srv.Client(),
		RefreshInterval: time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, kFallback.Start(context.Background()))
	defer kFallback.Close()
	peers := kFallback.Peers()
	require.Len(t, peers, 1)
	require.Equal(t, "10.2.0.10:4090", peers[0].Addr)
}

func TestKubernetesDiscoverer_DefaultTLSMinVersion13(t *testing.T) {
	k, err := NewKubernetesDiscoverer(KubernetesOptions{
		Namespace: "erpc-ns",
		Service:   "erpc-headless",
		Token:     "test-sa-token",
	})
	require.NoError(t, err)
	tr, ok := k.client.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, tr.TLSClientConfig)
	require.Equal(t, uint16(tls.VersionTLS13), tr.TLSClientConfig.MinVersion)
	require.Empty(t, tr.TLSClientConfig.CurvePreferences)
}
