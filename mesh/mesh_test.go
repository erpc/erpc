package mesh_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/erpc/erpc/mesh/transport/direct"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestMesh_ZeroRedisSharedStateAndHeadMeshOverDirectHTTP2(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	regs := make([]data.SharedStateRegistry, n)

	for i := 0; i < n; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self: discovery.Peer{
				ID:     fmt.Sprintf("pod-%d", i),
				Region: "us-east-1",
			},
			Listen:         "127.0.0.1:0",
			Discoverer:     discs[i],
			RequestTimeout: 25 * time.Millisecond,
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		meshes[i] = m
		regs[i] = mesh.NewSharedStateRegistry(ctx, &lg, m, nil)
	}
	t.Cleanup(func() {
		for _, m := range meshes {
			_ = m.Close()
		}
	})

	all := make([]discovery.Peer, n)
	for i := 0; i < n; i++ {
		all[i] = meshes[i].Self()
	}
	for i := 0; i < n; i++ {
		discs[i].Update(all)
	}
	for i := 0; i < n; i++ {
		m := meshes[i]
		require.Eventually(t, func() bool {
			return len(m.Peers(transport.ScopeRegion)) == n-1
		}, time.Second, 5*time.Millisecond)
	}

	// 1. CounterInt64 propagates across all 3 pods with ZERO Redis.
	c0 := regs[0].GetCounterInt64("evm/latest/up1", 1024)
	c1 := regs[1].GetCounterInt64("evm/latest/up1", 1024)
	c2 := regs[2].GetCounterInt64("evm/latest/up1", 1024)
	time.Sleep(30 * time.Millisecond) // allow bootstrap WatchCounterInt64 tasks to attach

	c0.TryUpdate(ctx, 123456, time.Now())
	require.Eventually(t, func() bool {
		return c1.GetValue() == 123456 && c2.GetValue() == 123456
	}, 2*time.Second, 10*time.Millisecond)

	// 2. SharedHeadVariable (Head Mesh) elects 1 leader and broadcasts raw headers to followers.
	hm0 := regs[0].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	hm1 := regs[1].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	hm2 := regs[2].(data.HeadMeshRegistry).GetSharedHead("latestHead/up1")
	time.Sleep(30 * time.Millisecond)

	got1 := make(chan data.SharedHeadState, 1)
	got2 := make(chan data.SharedHeadState, 1)
	hm1.OnHeader(func(st data.SharedHeadState) { got1 <- st })
	hm2.OnHeader(func(st data.SharedHeadState) { got2 <- st })

	// Exactly one pod acquires the HRW lease.
	leases := 0
	for _, hm := range []data.SharedHeadVariable{hm0, hm1, hm2} {
		won, err := hm.TryAcquireLease(ctx, 15*time.Second)
		require.NoError(t, err)
		if won {
			leases++
		}
	}
	require.Equal(t, 1, leases)

	// Broadcast header from pod-0; pod-1 and pod-2 receive verbatim RawHeader.
	err := hm0.Publish(ctx, data.SharedHeadState{
		Number:    999,
		Hash:      "0xabc",
		RawHeader: []byte(`{"number":"0x3e7","hash":"0xabc"}`),
		SentAt:    time.Now().UnixNano(),
		Leader:    true,
	}, time.Minute)
	require.NoError(t, err)

	for _, ch := range []chan data.SharedHeadState{got1, got2} {
		select {
		case st := <-ch:
			require.Equal(t, int64(999), st.Number)
			require.Equal(t, "0xabc", st.Hash)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for peer-to-peer shared head")
		}
	}

	// 3. ConnectorAdapter.Lock honors HRW lease denial (only 1 owner acquires lock)
	// and Get reads authoritative owner state instead of a stale peer-local cache.
	adapters := make([]*mesh.ConnectorAdapter, n)
	for i := 0; i < n; i++ {
		adapters[i] = mesh.NewConnectorAdapter(meshes[i], transport.ScopeRegion)
	}
	locked := 0
	for i := 0; i < n; i++ {
		lk, lerr := adapters[i].Lock(ctx, "counter-reconcile-key", 10*time.Second, time.Second)
		if lerr == nil && lk != nil {
			locked++
		} else {
			require.ErrorContains(t, lerr, "lock already taken")
		}
	}
	require.Equal(t, 1, locked, "exactly one peer may hold the distributed lock")

	// Seed a newer value via Set (writes to HRW owner) and ensure a non-owner with
	// a stale local entry observes the owner's newer value via Get.
	ttl := time.Minute
	require.NoError(t, adapters[0].Set(ctx, "cnt/k1", "value", []byte("v1"), &ttl))
	require.NoError(t, adapters[1].Set(ctx, "cnt/k1", "value", []byte("v2"), &ttl))
	gotVal, err := adapters[0].Get(ctx, data.ConnectorMainIndex, "cnt/k1", "value", nil)
	require.NoError(t, err)
	require.Equal(t, []byte("v2"), gotVal)

	// 4. Non-owner one-shot counter broadcast (e.g. operator cordon) reconciles on the
	// elected HRW KV owner so a third joining replica reading via Get observes it.
	const oneShotKey = "cordon/admin/up-x"
	nonOwnerIdx := 0
	for i := 0; i < n; i++ {
		if _, lerr := adapters[i].Lock(ctx, oneShotKey, 10*time.Second, time.Second); lerr != nil {
			nonOwnerIdx = i
			break
		}
	}
	oneShotState := data.CounterInt64State{Value: 1, UpdatedAt: time.Now().UnixMilli(), UpdatedBy: fmt.Sprintf("pod-%d", nonOwnerIdx)}
	require.NoError(t, adapters[nonOwnerIdx].PublishCounterInt64(ctx, oneShotKey, oneShotState))
	require.Eventually(t, func() bool {
		raw, gerr := adapters[(nonOwnerIdx+1)%n].Get(ctx, data.ConnectorMainIndex, oneShotKey, "value", nil)
		return gerr == nil && len(raw) > 0
	}, time.Second, 15*time.Millisecond, "HRW owner must reconcile non-owner broadcast into authoritative KV for late joiners")
}

func TestMesh_NativeMutualTLSRejectsUnauthenticatedClient(t *testing.T) {
	dir := t.TempDir()

	// Generate ephemeral CA + leaf cert (valid for 127.0.0.1, serverAuth + clientAuth).
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mesh-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "mesh-peer"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)

	caFile := filepath.Join(dir, "ca.crt")
	certFile := filepath.Join(dir, "peer.crt")
	keyFile := filepath.Join(dir, "peer.key")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER}), 0o600))

	enabled := true
	cfg := &common.MeshConfig{
		Enabled:    &enabled,
		InstanceId: "mtls-pod-1",
		Region:     "us-east-1",
		Listen:     "127.0.0.1:0",
		TLS: &common.TLSConfig{
			Enabled:  true,
			CertFile: certFile,
			KeyFile:  keyFile,
			CAFile:   caFile,
		},
		Discovery: &common.MeshDiscoveryConfig{Driver: "static"},
	}
	require.NoError(t, cfg.SetDefaults("mtls-cluster"))
	require.NoError(t, cfg.Validate())

	lg := zerolog.Nop()
	m, err := mesh.NewFromConfig(context.Background(), &lg, cfg)
	require.NoError(t, err)
	require.NoError(t, m.Start(context.Background()))
	defer m.Close()

	addr := m.Self().Addr
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	// 1. Client WITHOUT a client certificate must be rejected by server mTLS.
	noCertClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool, MinVersion: tls.VersionTLS12},
		},
		Timeout: time.Second,
	}
	respNoCert, errNoCert := noCertClient.Get("https://" + addr + "/mesh/v1/info")
	if errNoCert == nil {
		_ = respNoCert.Body.Close()
	}
	require.Error(t, errNoCert, "client without a trusted client certificate must be rejected by mTLS")

	// 2. Client WITH a trusted CA-signed peer certificate succeeds (with zero bearer token).
	peerCert, err := tls.LoadX509KeyPair(certFile, keyFile)
	require.NoError(t, err)
	mtlsClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      caPool,
				Certificates: []tls.Certificate{peerCert},
				MinVersion:   tls.VersionTLS12,
			},
		},
		Timeout: time.Second,
	}
	respOK, errOK := mtlsClient.Get("https://" + addr + "/mesh/v1/info")
	require.NoError(t, errOK)
	defer respOK.Body.Close()
	require.Equal(t, http.StatusOK, respOK.StatusCode)
}

func TestMesh_NewFromConfig_RedisWithFailsafePolicy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	enabled := true
	cfg := &common.MeshConfig{
		Enabled:    &enabled,
		InstanceId: "redis-fs-pod",
		Region:     "us-east-1",
		Transport: &common.MeshTransportConfig{
			Driver: "redis",
			Redis: &common.MeshRedisTransportConfig{
				Connector: &common.ConnectorConfig{
					Id:     "mesh-redis-fs",
					Driver: common.DriverRedis,
					Redis: &common.RedisConnectorConfig{
						URI:         "redis://127.0.0.1:1",
						InitTimeout: common.Duration(25 * time.Millisecond),
					},
					FailsafeForGets: []*common.FailsafeConfig{{
						Retry: &common.RetryPolicyConfig{
							MaxAttempts: 2,
							Delay:       common.Duration(5 * time.Millisecond),
						},
					}},
				},
			},
		},
	}
	require.NoError(t, cfg.SetDefaults("fs-cluster"))
	require.NoError(t, cfg.Validate())

	m, err := mesh.NewFromConfig(ctx, &lg, cfg)
	require.NoError(t, err, "FailsafeConnector wrapping RedisConnector must be accepted by mesh Redis transport")
	require.NotNil(t, m)
	_ = m.Close()
}

func TestMesh_SharedCounterPersistence_RollbackGuardAndOwnerCombinations(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lg := zerolog.Nop()

	const n = 3
	meshes := make([]*mesh.Mesh, n)
	discs := make([]*discovery.StaticDiscoverer, n)
	regs := make([]data.SharedStateRegistry, n)

	for i := 0; i < n; i++ {
		followerOnly := i == 2 // pod-2 can own KV keys while excluded from lock leases
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := direct.New(direct.Options{
			Self: discovery.Peer{
				ID:           fmt.Sprintf("pod-%d", i),
				Region:       "us-east-1",
				FollowerOnly: followerOnly,
			},
			Listen:         "127.0.0.1:0",
			Discoverer:     discs[i],
			RequestTimeout: 50 * time.Millisecond,
		})
		require.NoError(t, err)
		m, err := mesh.New(mesh.Options{Transport: tr, FollowerOnly: followerOnly, Logger: &lg})
		require.NoError(t, err)
		require.NoError(t, m.Start(ctx))
		meshes[i] = m
		regs[i] = mesh.NewSharedStateRegistry(ctx, &lg, m, nil)
	}
	t.Cleanup(func() {
		for _, m := range meshes {
			_ = m.Close()
		}
	})

	all := make([]discovery.Peer, n)
	for i := 0; i < n; i++ {
		all[i] = meshes[i].Self()
	}
	for i := 0; i < n; i++ {
		discs[i].Update(all)
	}
	for i := 0; i < n; i++ {
		m := meshes[i]
		require.Eventually(t, func() bool {
			return len(m.Peers(transport.ScopeRegion)) == n-1
		}, time.Second, 5*time.Millisecond)
	}

	// Find a counter key whose KV owner is follower-only pod-2 (so pod-2 owns KV
	// but CANNOT acquire the lock lease) to cover the KV-owner != lock-owner split.
	var followerKVKey string
	for i := 0; i < 200; i++ {
		cand := fmt.Sprintf("cordon/admin/up-%d", i)
		owner, ok := meshes[0].Transport().Owner(transport.ScopeRegion, "shared/kv/mesh/"+cand+"|value")
		if ok && owner.ID == "pod-2" {
			followerKVKey = cand
			break
		}
	}
	require.NotEmpty(t, followerKVKey, "expected a key whose KV owner is follower-only pod-2")

	// 1. Head counter small-rollback guard: advance head to 101 across all 3 pods,
	// then have a lagging peer publish 100 with a LATER timestamp. The owner must
	// reject 100 so a joining pod-3 bootstraps 101 (not 100).
	c0 := regs[0].GetCounterInt64("evm/latest/up-guard", 1024)
	c1 := regs[1].GetCounterInt64("evm/latest/up-guard", 1024)
	c2 := regs[2].GetCounterInt64("evm/latest/up-guard", 1024)
	time.Sleep(40 * time.Millisecond)

	c0.TryUpdate(ctx, 101, time.Now())
	require.Eventually(t, func() bool {
		return c1.GetValue() == 101 && c2.GetValue() == 101
	}, 2*time.Second, 10*time.Millisecond)

	// Send a lagging head broadcast (100 with a future timestamp) over the raw counter topic.
	lagTopic := mesh.NewTopic[struct {
		Key   string                 `json:"k"`
		State data.CounterInt64State `json:"s"`
	}](meshes[0], "shared/counter", transport.ScopeRegion)
	require.NoError(t, lagTopic.Publish(ctx, "mesh/evm/latest/up-guard", struct {
		Key   string                 `json:"k"`
		State data.CounterInt64State `json:"s"`
	}{
		Key: "mesh/evm/latest/up-guard",
		State: data.CounterInt64State{
			Value:     100,
			UpdatedAt: time.Now().Add(5 * time.Second).UnixMilli(),
			UpdatedBy: "lagging-peer",
		},
	}))
	time.Sleep(60 * time.Millisecond)

	// 2. Follower-only KV owner publishes a one-shot cordon update (cannot acquire lock
	// lease, and Publish does not echo to self): it must persist locally so pod-3 reads it.
	cordon2 := regs[2].GetCounterInt64(followerKVKey, 0)
	time.Sleep(40 * time.Millisecond)
	cordon2.TryUpdate(ctx, 1, time.Now())
	time.Sleep(60 * time.Millisecond)

	// 3. Spin up pod-3 AFTER both updates and verify it bootstraps 101 (lagging 100
	// was rejected) and cordon=1 (follower-only KV owner persisted its update).
	disc3 := discovery.NewStaticDiscoverer(all)
	tr3, err := direct.New(direct.Options{
		Self:           discovery.Peer{ID: "pod-3", Region: "us-east-1"},
		Listen:         "127.0.0.1:0",
		Discoverer:     disc3,
		RequestTimeout: 50 * time.Millisecond,
	})
	require.NoError(t, err)
	m3, err := mesh.New(mesh.Options{Transport: tr3, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, m3.Start(ctx))
	t.Cleanup(func() { _ = m3.Close() })
	require.Eventually(t, func() bool {
		return len(m3.Peers(transport.ScopeRegion)) == n
	}, time.Second, 5*time.Millisecond)

	reg3 := mesh.NewSharedStateRegistry(ctx, &lg, m3, nil)
	c3 := reg3.GetCounterInt64("evm/latest/up-guard", 1024)
	cordon3 := reg3.GetCounterInt64(followerKVKey, 0)

	require.Eventually(t, func() bool {
		return c3.GetValue() == 101 && cordon3.GetValue() == 1
	}, 2*time.Second, 15*time.Millisecond, "joining replica must bootstrap accepted head 101 (not lagging 100) and follower-owned cordon 1")

	// 4. Explicit Rewind from a non-owner must be accepted and persisted by the owner.
	require.True(t, c1.Rewind(90))
	require.Eventually(t, func() bool {
		return c0.GetValue() == 90 && c2.GetValue() == 90
	}, 2*time.Second, 15*time.Millisecond)

	// Verify a fifth pod joining after Rewind bootstraps 90.
	disc4 := discovery.NewStaticDiscoverer(all)
	tr4, err := direct.New(direct.Options{
		Self:           discovery.Peer{ID: "pod-4", Region: "us-east-1"},
		Listen:         "127.0.0.1:0",
		Discoverer:     disc4,
		RequestTimeout: 50 * time.Millisecond,
	})
	require.NoError(t, err)
	m4, err := mesh.New(mesh.Options{Transport: tr4, Logger: &lg})
	require.NoError(t, err)
	require.NoError(t, m4.Start(ctx))
	t.Cleanup(func() { _ = m4.Close() })
	require.Eventually(t, func() bool {
		return len(m4.Peers(transport.ScopeRegion)) == n
	}, time.Second, 5*time.Millisecond)
	reg4 := mesh.NewSharedStateRegistry(ctx, &lg, m4, nil)
	c4 := reg4.GetCounterInt64("evm/latest/up-guard", 1024)
	require.Eventually(t, func() bool {
		return c4.GetValue() == 90
	}, 2*time.Second, 15*time.Millisecond, "joining replica must bootstrap explicit rewind value 90")
}
