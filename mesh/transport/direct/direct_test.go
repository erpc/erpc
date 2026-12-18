package direct

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func startDirectCluster(t *testing.T, n int, regionFn func(i int) string, authToken string, reqTimeout time.Duration) ([]*DirectTransport, []*discovery.StaticDiscoverer) {
	t.Helper()
	ctx := context.Background()
	nodes := make([]*DirectTransport, n)
	discs := make([]*discovery.StaticDiscoverer, n)

	for i := 0; i < n; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := New(Options{
			Self: discovery.Peer{
				ID:     fmt.Sprintf("pod-%d", i),
				Region: regionFn(i),
				Zone:   fmt.Sprintf("%s-a", regionFn(i)),
			},
			Listen:                  "127.0.0.1:0",
			AuthToken:               authToken,
			Discoverer:              discs[i],
			RequestTimeout:          reqTimeout,
			CrossRegionTimeout:      50 * time.Millisecond,
			CircuitBreakerThreshold: 2,
			CircuitBreakerCooldown:  500 * time.Millisecond,
		})
		require.NoError(t, err)
		require.NoError(t, tr.Start(ctx))
		nodes[i] = tr
	}

	allPeers := make([]discovery.Peer, n)
	for i := 0; i < n; i++ {
		allPeers[i] = nodes[i].Self()
	}
	for i := 0; i < n; i++ {
		discs[i].Update(allPeers)
	}
	for i := 0; i < n; i++ {
		nd := nodes[i]
		require.Eventually(t, func() bool {
			return len(nd.Peers(transport.ScopeGlobal)) == n-1
		}, time.Second, 5*time.Millisecond)
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			_ = node.Close()
		}
	})
	return nodes, discs
}

func TestDirectTransport_PubSubStoreZstdAndZeroRTTLease(t *testing.T) {
	nodes, _ := startDirectCluster(t, 3, func(int) string { return "us-east-1" }, "secret-token", 25*time.Millisecond)

	// 1. PubSub topic delivery across all 3 HTTP/2 h2c pods.
	var mu sync.Mutex
	got := make(map[string]string)
	doneCh := make(chan struct{}, 4)

	for i := 1; i < 3; i++ {
		id := nodes[i].Self().ID
		nodes[i].RegisterTopic("poller/evm/latest", func(_ context.Context, msg transport.Message) {
			mu.Lock()
			got[id] = string(msg.Payload)
			mu.Unlock()
			doneCh <- struct{}{}
		})
	}

	require.NoError(t, nodes[0].Publish(context.Background(), transport.ScopeRegion, "poller/evm/latest", "eth:1", []byte(`{"n":100}`)))
	for i := 0; i < 2; i++ {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for HTTP/2 topic push")
		}
	}
	mu.Lock()
	require.Equal(t, `{"n":100}`, got["pod-1"])
	require.Equal(t, `{"n":100}`, got["pod-2"])
	mu.Unlock()

	// 1b. Large topic push (> 512B, e.g. 12KiB block header) round-trips over zstd.
	largeHeader := bytes.Repeat([]byte(`"0x1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",`), 180)
	require.NoError(t, nodes[0].Publish(context.Background(), transport.ScopeRegion, "poller/evm/latest", "eth:1", largeHeader))
	for i := 0; i < 2; i++ {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for zstd-compressed topic push")
		}
	}
	mu.Lock()
	require.Equal(t, string(largeHeader), got["pod-1"])
	require.Equal(t, string(largeHeader), got["pod-2"])
	mu.Unlock()

	// 2. Store.Get with zstd compression (> 512B payload) routed to owning peer.
	bigPayload := bytes.Repeat([]byte(`{"transactionHash":"0xdeadbeef","logs":[]},`), 100)
	var servedBy atomic.Int32
	for _, nd := range nodes {
		nd := nd
		nd.RegisterStore("chain/receipts", func(_ context.Context, key string) ([]byte, bool, error) {
			if key == "evm:1/0xblock1" && nd.Self().ID == "pod-2" {
				servedBy.Add(1)
				return bigPayload, true, nil
			}
			return nil, false, nil
		}, nil)
	}

	val, peerID, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "evm:1/0xblock1", &transport.GetOptions{
		PreferredPeer: "pod-2",
	})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "pod-2", peerID)
	require.Equal(t, bigPayload, val)
	require.Equal(t, int32(1), servedBy.Load())

	// 3. Zero-RTT HRW lease elects exactly 1 owner across the 3-node cluster.
	owners := 0
	for _, nd := range nodes {
		won, err := nd.TryAcquireLease(context.Background(), transport.ScopeRegion, "upstream-rpc-1", 15*time.Second)
		require.NoError(t, err)
		if won {
			owners++
		}
	}
	require.Equal(t, 1, owners)
}

func TestDirectTransport_SlowPeerBoundedTimeoutAndCircuitBreaker(t *testing.T) {
	nodes, _ := startDirectCluster(t, 2, func(int) string { return "us-east-1" }, "", 10*time.Millisecond)

	// Pod-1 stalls for 80ms — far above pod-0's 10ms Store.Get budget.
	nodes[1].RegisterStore("chain/receipts", func(ctx context.Context, _ string) ([]byte, bool, error) {
		select {
		case <-time.After(80 * time.Millisecond):
			return []byte("late"), true, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}, nil)

	// Two timeouts trip pod-1's circuit breaker (threshold=2).
	for attempt := 0; attempt < 2; attempt++ {
		start := time.Now()
		_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "k1", nil)
		elapsed := time.Since(start)
		require.NoError(t, err)
		require.False(t, found)
		require.Less(t, elapsed, 40*time.Millisecond, "must enforce hard Get deadline")
	}

	// Third call must short-circuit instantaneously via open breaker (< 1ms).
	require.Equal(t, 1, nodes[0].Breaker().OpenCount(time.Now()))
	start := time.Now()
	_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "k1", nil)
	require.NoError(t, err)
	require.False(t, found)
	require.Less(t, time.Since(start), 2*time.Millisecond, "breaker open must return immediately")
}

func TestDirectTransport_RegionVsGlobalScoping(t *testing.T) {
	nodes, _ := startDirectCluster(t, 3, func(i int) string {
		if i < 2 {
			return "us-east-1"
		}
		return "eu-central-1"
	}, "", 25*time.Millisecond)

	// Regional scope on pod-0 sees only pod-1, NOT eu-central-1 pod-2.
	regPeers := nodes[0].Peers(transport.ScopeRegion)
	require.Len(t, regPeers, 1)
	require.Equal(t, "pod-1", regPeers[0].ID)

	// Global scope sees both pod-1 and pod-2 and can pull immutable data cross-region.
	globPeers := nodes[0].Peers(transport.ScopeGlobal)
	require.Len(t, globPeers, 2)

	nodes[2].RegisterStore("chain/receipts", func(_ context.Context, key string) ([]byte, bool, error) {
		if key == "immutable-block" {
			return []byte("eu-data"), true, nil
		}
		return nil, false, nil
	}, nil)

	// Regional pull misses because pod-2 is in another region.
	_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "immutable-block", nil)
	require.NoError(t, err)
	require.False(t, found)

	// Global pull succeeds across regions.
	val, peerID, found, err := nodes[0].Get(context.Background(), transport.ScopeGlobal, "chain/receipts", "immutable-block", nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "pod-2", peerID)
	require.Equal(t, []byte("eu-data"), val)
}

func TestDirectTransport_DNSHandshakeEnrichmentAndGossipDedup(t *testing.T) {
	ctx := context.Background()

	// 1. Handshake enrichment: DNS-like IP-only discovery (no ID, no Region)
	// learns peer ID, Region, Zone and filters Self automatically.
	disc0 := discovery.NewStaticDiscoverer(nil)
	disc1 := discovery.NewStaticDiscoverer(nil)
	n0, err := New(Options{
		Self:              discovery.Peer{ID: "alpha", Region: "us-west-2", Zone: "us-west-2a"},
		Listen:            "127.0.0.1:0",
		Discoverer:        disc0,
		DirectFanoutLimit: 1, // force gossip mode with TTL
		GossipFanout:      2,
	})
	require.NoError(t, err)
	require.NoError(t, n0.Start(ctx))
	defer n0.Close()

	n1, err := New(Options{
		Self:              discovery.Peer{ID: "beta", Region: "us-west-2", Zone: "us-west-2b"},
		Listen:            "127.0.0.1:0",
		Discoverer:        disc1,
		DirectFanoutLimit: 1,
		GossipFanout:      2,
	})
	require.NoError(t, err)
	require.NoError(t, n1.Start(ctx))
	defer n1.Close()

	n2, err := New(Options{
		Self:              discovery.Peer{ID: "gamma", Region: "us-west-2", Zone: "us-west-2c"},
		Listen:            "127.0.0.1:0",
		Discoverer:        discovery.NewStaticDiscoverer([]discovery.Peer{{Addr: n1.Self().Addr}}),
		DirectFanoutLimit: 1,
		GossipFanout:      2,
	})
	require.NoError(t, err)
	require.NoError(t, n2.Start(ctx))
	defer n2.Close()

	// Feed IP-only (Addr-only) DNS-style records including Self into n0 and n1.
	disc0.Update([]discovery.Peer{
		{Addr: n0.Self().Addr},
		{Addr: n1.Self().Addr},
	})
	disc1.Update([]discovery.Peer{
		{Addr: n0.Self().Addr},
		{Addr: n1.Self().Addr},
		{Addr: n2.Self().Addr},
	})

	require.Eventually(t, func() bool {
		ps := n0.Peers(transport.ScopeRegion)
		return len(ps) == 1 && ps[0].ID == "beta" && ps[0].Zone == "us-west-2b"
	}, 2*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		return len(n1.Peers(transport.ScopeRegion)) == 2
	}, 2*time.Second, 10*time.Millisecond)

	// 2. Gossip forwarding from n0 -> n1 -> n2 delivers exactly once (deduped).
	var recv2 atomic.Int32
	n2.RegisterTopic("gossip/test", func(_ context.Context, msg transport.Message) {
		if string(msg.Payload) == "hello-gossip" {
			recv2.Add(1)
		}
	})

	// Make n0 see 2 peers? With DirectFanoutLimit=1 and 1 peer (n1), n0 sends direct;
	// test n1 (2 peers > limit 1) publishing in gossip mode reaching both n0 and n2 once!
	var recv0 atomic.Int32
	n0.RegisterTopic("gossip/test", func(_ context.Context, msg transport.Message) {
		if string(msg.Payload) == "hello-gossip" {
			recv0.Add(1)
		}
	})
	require.NoError(t, n1.Publish(ctx, transport.ScopeRegion, "gossip/test", "k", []byte("hello-gossip")))
	require.Eventually(t, func() bool {
		return recv0.Load() == 1 && recv2.Load() == 1
	}, 2*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(1), recv0.Load())
	require.Equal(t, int32(1), recv2.Load())
}

func TestDirectTransport_ZstdBombRejectedBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	disc := discovery.NewStaticDiscoverer(nil)
	node, err := New(Options{
		Self:          discovery.Peer{ID: "bomb-target", Region: "us-east-1"},
		Listen:        "127.0.0.1:0",
		Discoverer:    disc,
		MaxPushBytes:  1024,
		MaxStoreBytes: 4096,
	})
	require.NoError(t, err)
	require.NoError(t, node.Start(ctx))
	defer node.Close()

	var putCalled atomic.Int32
	node.RegisterStore("kv", nil, func(_ context.Context, _ string, _ []byte, _ time.Duration) error {
		putCalled.Add(1)
		return nil
	})
	var topicCalled atomic.Int32
	node.RegisterTopic("t", func(_ context.Context, _ transport.Message) {
		topicCalled.Add(1)
	})

	enc, err := zstd.NewWriter(nil, zstd.WithWindowSize(256<<10))
	require.NoError(t, err)
	defer enc.Close()

	// Compress a 512 KiB zero bomb -> tiny on the wire (< 100 bytes), far above MaxStoreBytes (4096).
	bomb := bytes.Repeat([]byte("A"), 512<<10)
	wireBomb := enc.EncodeAll(bomb, nil)
	require.Less(t, len(wireBomb), 1024)

	// 1. PUT bomb to /mesh/v1/kv must return 413 and never invoke store putter.
	kvReq, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+node.Self().Addr+"/mesh/v1/kv?ns=kv&k=k1", bytes.NewReader(wireBomb))
	require.NoError(t, err)
	kvReq.Header.Set("Content-Encoding", "zstd")
	kvResp, err := http.DefaultClient.Do(kvReq)
	require.NoError(t, err)
	_ = kvResp.Body.Close()
	require.Equal(t, http.StatusRequestEntityTooLarge, kvResp.StatusCode)
	require.Equal(t, int32(0), putCalled.Load())

	// 2. POST bomb to /mesh/v1/push must return 413 and never invoke topic handler.
	pushReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+node.Self().Addr+"/mesh/v1/push", bytes.NewReader(wireBomb))
	require.NoError(t, err)
	pushReq.Header.Set("Content-Encoding", "zstd")
	pushResp, err := http.DefaultClient.Do(pushReq)
	require.NoError(t, err)
	_ = pushResp.Body.Close()
	require.Equal(t, http.StatusRequestEntityTooLarge, pushResp.StatusCode)
	require.Equal(t, int32(0), topicCalled.Load())
}

func TestDirectTransport_PushOnlyHalfOpenBreakerRecovery(t *testing.T) {
	ctx := context.Background()
	disc0 := discovery.NewStaticDiscoverer(nil)
	disc1 := discovery.NewStaticDiscoverer(nil)

	n0, err := New(Options{
		Self:                    discovery.Peer{ID: "sender", Region: "us-east-1"},
		Listen:                  "127.0.0.1:0",
		Discoverer:              disc0,
		CircuitBreakerThreshold: 1,
		CircuitBreakerCooldown:  60 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, n0.Start(ctx))
	defer n0.Close()

	n1, err := New(Options{
		Self:       discovery.Peer{ID: "receiver", Region: "us-east-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: disc1,
	})
	require.NoError(t, err)
	require.NoError(t, n1.Start(ctx))
	defer n1.Close()

	disc0.Update([]discovery.Peer{n0.Self(), n1.Self()})
	require.Eventually(t, func() bool {
		return len(n0.Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	// Trip breaker for receiver on n0, then wait for cooldown to expire.
	n0.Breaker().RecordFailure("receiver", time.Now())
	require.True(t, n0.Breaker().IsOpen("receiver", time.Now()))
	time.Sleep(80 * time.Millisecond)

	// Publish ONLY a topic push (zero GETs): half-open probe must be claimed only
	// by the worker so the recovered receiver receives the message and closes the breaker.
	got := make(chan string, 1)
	n1.RegisterTopic("recover/topic", func(_ context.Context, msg transport.Message) {
		got <- string(msg.Payload)
	})
	require.NoError(t, n0.Publish(ctx, transport.ScopeRegion, "recover/topic", "k1", []byte("recovered")))

	select {
	case v := <-got:
		require.Equal(t, "recovered", v)
	case <-time.After(time.Second):
		t.Fatal("push-only half-open probe failed to deliver after breaker cooldown")
	}
	require.Equal(t, 0, n0.Breaker().OpenCount(time.Now()))
}

func TestDirectTransport_SingleDeadlineAcrossPrimaryAndFallback(t *testing.T) {
	nodes, _ := startDirectCluster(t, 3, func(int) string { return "us-east-1" }, "", 20*time.Millisecond)

	// Both pod-1 and pod-2 stall for 100ms — far above pod-0's 20ms total lookup budget.
	for _, nd := range nodes[1:] {
		nd.RegisterStore("slow/ns", func(ctx context.Context, _ string) ([]byte, bool, error) {
			select {
			case <-time.After(100 * time.Millisecond):
				return []byte("late"), true, nil
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}, nil)
	}

	start := time.Now()
	_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "slow/ns", "k1", &transport.GetOptions{
		Timeout: 20 * time.Millisecond,
	})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.False(t, found)
	require.Less(t, elapsed, 38*time.Millisecond, "primary + fallback must share one 20ms lookup deadline, not spend 2x")
}

func TestDirectTransport_CustomInstanceIDOverridesDiscoveredPodName(t *testing.T) {
	ctx := context.Background()
	disc0 := discovery.NewStaticDiscoverer(nil)
	disc1 := discovery.NewStaticDiscoverer(nil)

	n0, err := New(Options{
		Self:       discovery.Peer{ID: "custom-alpha", Region: "us-east-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: disc0,
	})
	require.NoError(t, err)
	require.NoError(t, n0.Start(ctx))
	defer n0.Close()

	n1, err := New(Options{
		Self:       discovery.Peer{ID: "custom-beta", Region: "us-east-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: disc1,
	})
	require.NoError(t, err)
	require.NoError(t, n1.Start(ctx))
	defer n1.Close()

	// Simulate Kubernetes EndpointSlices where discovered IDs are pod names ("k8s-pod-0"/"k8s-pod-1")
	// and Region is already populated, differing from each node's configured mesh.instanceId.
	k8sSnap := []discovery.Peer{
		{ID: "k8s-pod-0", Addr: n0.Self().Addr, Region: "us-east-1"},
		{ID: "k8s-pod-1", Addr: n1.Self().Addr, Region: "us-east-1"},
	}
	disc0.Update(k8sSnap)
	disc1.Update(k8sSnap)

	require.Eventually(t, func() bool {
		p0 := n0.Peers(transport.ScopeRegion)
		p1 := n1.Peers(transport.ScopeRegion)
		return len(p0) == 1 && p0[0].ID == "custom-beta" && len(p1) == 1 && p1[0].ID == "custom-alpha"
	}, 2*time.Second, 10*time.Millisecond)

	// Both pods must hash identical advertised IDs and agree on exactly 1 owner for every key.
	for i := 0; i < 25; i++ {
		k := fmt.Sprintf("upstream-key-%d", i)
		o0, ok0 := n0.Owner(transport.ScopeRegion, k)
		o1, ok1 := n1.Owner(transport.ScopeRegion, k)
		require.True(t, ok0 && ok1)
		require.Equal(t, o0.ID, o1.ID, "pods must elect identical owner for key %s", k)
	}
}

func TestDirectTransport_FollowerOnlyExcludedFromLeaseElection(t *testing.T) {
	ctx := context.Background()
	discs := make([]*discovery.StaticDiscoverer, 3)
	nodes := make([]*DirectTransport, 3)
	for i := 0; i < 3; i++ {
		discs[i] = discovery.NewStaticDiscoverer(nil)
		tr, err := New(Options{
			Self: discovery.Peer{
				ID:           fmt.Sprintf("pod-%d", i),
				Region:       "us-east-1",
				FollowerOnly: i == 2,
			},
			Listen:     "127.0.0.1:0",
			Discoverer: discs[i],
		})
		require.NoError(t, err)
		require.NoError(t, tr.Start(ctx))
		defer tr.Close()
		nodes[i] = tr
	}

	all := []discovery.Peer{nodes[0].Self(), nodes[1].Self(), nodes[2].Self()}
	for i := 0; i < 3; i++ {
		discs[i].Update(all)
	}
	for i := 0; i < 3; i++ {
		nd := nodes[i]
		require.Eventually(t, func() bool {
			return len(nd.Peers(transport.ScopeRegion)) == 2
		}, 2*time.Second, 10*time.Millisecond)
	}

	// Across 50 keys, EVERY key must elect exactly 1 active leader from {pod-0, pod-1}
	// and NEVER leave 0 leaders when a key hashes to follower-only pod-2.
	for i := 0; i < 50; i++ {
		k := fmt.Sprintf("lease-key-%d", i)
		leaders := 0
		for idx, nd := range nodes {
			won, err := nd.TryAcquireLease(ctx, transport.ScopeRegion, k, time.Second)
			require.NoError(t, err)
			if won {
				require.NotEqual(t, 2, idx, "follower-only pod must never win a lease")
				leaders++
			}
		}
		require.Equal(t, 1, leaders, "every key must elect exactly 1 non-follower leader (key=%s)", k)
	}

	// Follower-only pod-2 still receives topic broadcasts.
	got := make(chan string, 1)
	nodes[2].RegisterTopic("head/test", func(_ context.Context, msg transport.Message) {
		got <- string(msg.Payload)
	})
	require.NoError(t, nodes[0].Publish(ctx, transport.ScopeRegion, "head/test", "k", []byte("hdr")))
	select {
	case v := <-got:
		require.Equal(t, "hdr", v)
	case <-time.After(time.Second):
		t.Fatal("follower-only pod must still receive published heads")
	}
}

func TestDirectTransport_GlobalGetReservesAttemptForRemoteWriteOwner(t *testing.T) {
	// 3 peers in us-east-1 (pod-0 reader, pod-1 & pod-2 local peers) + 1 remote peer in eu-central-1 (pod-3).
	nodes, _ := startDirectCluster(t, 4, func(i int) string {
		if i < 3 {
			return "us-east-1"
		}
		return "eu-central-1"
	}, "", 25*time.Millisecond)

	// Find a key whose global HRW owner across all 4 nodes is the remote eu-central-1 node (pod-3).
	var remoteKey string
	for i := 0; i < 200; i++ {
		candidate := fmt.Sprintf("global-key-%d", i)
		owner, ok := nodes[0].Owner(transport.ScopeGlobal, "global/ns/"+candidate)
		if ok && owner.ID == "pod-3" {
			remoteKey = candidate
			break
		}
	}
	require.NotEmpty(t, remoteKey, "expected a key owned by remote pod-3")

	var mu sync.Mutex
	remoteStore := make(map[string][]byte)
	nodes[3].RegisterStore("global/ns",
		func(_ context.Context, k string) ([]byte, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			v, ok := remoteStore[k]
			return v, ok, nil
		},
		func(_ context.Context, k string, v []byte, _ time.Duration) error {
			mu.Lock()
			remoteStore[k] = append([]byte(nil), v...)
			mu.Unlock()
			return nil
		},
	)

	// Put from pod-0 stores on remote global HRW owner pod-3.
	require.NoError(t, nodes[0].Put(context.Background(), transport.ScopeGlobal, "global/ns", remoteKey, []byte("remote-value"), time.Minute))

	// Global Get from pod-0 WITHOUT PreferredPeer must find "remote-value" on pod-3
	// even though 2 local peers (pod-1, pod-2) exist and miss!
	val, peerID, found, err := nodes[0].Get(context.Background(), transport.ScopeGlobal, "global/ns", remoteKey, nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "pod-3", peerID)
	require.Equal(t, []byte("remote-value"), val)
}

func TestDirectTransport_StaggeredStartupHandshakeRetryAndPeersCallback(t *testing.T) {
	ctx := context.Background()

	// Pick an unused local TCP port for pod-b, then close the reservation listener
	// so pod-b is offline when pod-a starts.
	resLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addrB := resLn.Addr().String()
	require.NoError(t, resLn.Close())

	// Start pod-a with static discovery naming pod-b BEFORE pod-b is listening (never call Update again!).
	var peerChanges atomic.Int32
	nA, err := New(Options{
		Self:       discovery.Peer{ID: "stagger-a", Region: "us-east-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: discovery.NewStaticDiscoverer([]discovery.Peer{{Addr: addrB}}),
	})
	require.NoError(t, err)
	nA.SetOnPeersChanged(func() { peerChanges.Add(1) })
	require.NoError(t, nA.Start(ctx))
	defer nA.Close()

	// Pod-a's initial /mesh/v1/info probe fails because pod-b is still offline.
	time.Sleep(80 * time.Millisecond)
	require.Empty(t, nA.Peers(transport.ScopeRegion))

	// Now bring pod-b online on addrB without calling Update on pod-a's static discoverer.
	nB, err := New(Options{
		Self:       discovery.Peer{ID: "stagger-b", Region: "us-east-1"},
		Listen:     addrB,
		Discoverer: discovery.NewStaticDiscoverer([]discovery.Peer{{Addr: nA.Self().Addr}}),
	})
	require.NoError(t, err)
	require.NoError(t, nB.Start(ctx))
	defer nB.Close()

	// Pod-a's bounded-backoff handshake retry must automatically discover & admit stagger-b
	// and fire OnPeersChanged so both pods converge on identical membership.
	require.Eventually(t, func() bool {
		psA := nA.Peers(transport.ScopeRegion)
		psB := nB.Peers(transport.ScopeRegion)
		return len(psA) == 1 && psA[0].ID == "stagger-b" &&
			len(psB) == 1 && psB[0].ID == "stagger-a"
	}, 2*time.Second, 20*time.Millisecond)
	require.GreaterOrEqual(t, peerChanges.Load(), int32(1))

	// Replace occupant at stable addrB WITHOUT removing addrB from pod-a's static discovery:
	// new pod has a different instanceId AND FollowerOnly=true.
	require.NoError(t, nB.Close())
	nB2, err := New(Options{
		Self:       discovery.Peer{ID: "stagger-b-v2", Region: "us-east-1", FollowerOnly: true},
		Listen:     addrB,
		Discoverer: discovery.NewStaticDiscoverer([]discovery.Peer{{Addr: nA.Self().Addr}}),
	})
	require.NoError(t, err)
	require.NoError(t, nB2.Start(ctx))
	defer nB2.Close()

	// Next push from pod-a observes the new X-Mesh-Peer-Id / X-Mesh-Follower-Only headers
	// (or reconnect failure) and revalidates /mesh/v1/info automatically.
	require.NoError(t, nA.Publish(ctx, transport.ScopeRegion, "head/revalidate", "k", []byte("ping")))
	require.Eventually(t, func() bool {
		psA := nA.Peers(transport.ScopeRegion)
		return len(psA) == 1 && psA[0].ID == "stagger-b-v2" && psA[0].FollowerOnly
	}, 2*time.Second, 20*time.Millisecond, "stable address occupant replacement must update peer ID and FollowerOnly without discovery update")
}

func TestDirectTransport_TelemetryCallbacks(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	opCounts := make(map[string]int)
	opDurations := make(map[string]time.Duration)
	peerEvents := make(map[string]int)

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)

	nA, err := New(Options{
		Self:                    discovery.Peer{ID: "tel-a", Region: "eu-central-1"},
		Listen:                  "127.0.0.1:0",
		Discoverer:              discA,
		CircuitBreakerThreshold: 2,
		CircuitBreakerCooldown:  200 * time.Millisecond,
		OnTransportOp: func(op, outcome string, dur time.Duration) {
			mu.Lock()
			opCounts[op+":"+outcome]++
			opDurations[op+":"+outcome] += dur
			mu.Unlock()
		},
		OnPeerEvent: func(event string) {
			mu.Lock()
			peerEvents[event]++
			mu.Unlock()
		},
	})
	require.NoError(t, err)
	require.NoError(t, nA.Start(ctx))
	defer nA.Close()

	nB, err := New(Options{
		Self:       discovery.Peer{ID: "tel-b", Region: "eu-central-1"},
		Listen:     "127.0.0.1:0",
		Discoverer: discB,
	})
	require.NoError(t, err)
	require.NoError(t, nB.Start(ctx))

	nB.RegisterStore("tel/ns",
		func(_ context.Context, k string) ([]byte, bool, error) { return []byte("v-" + k), true, nil },
		func(_ context.Context, _ string, _ []byte, _ time.Duration) error { return nil },
	)

	peers := []discovery.Peer{nA.Self(), nB.Self()}
	discA.Update(peers)
	discB.Update(peers)

	require.Eventually(t, func() bool {
		return len(nA.Peers(transport.ScopeRegion)) == 1
	}, 2*time.Second, 10*time.Millisecond)

	// Push + Store Get -> record handshake:ok, push:ok, store_get:ok with positive RTT and peer admitted.
	require.NoError(t, nA.Publish(ctx, transport.ScopeRegion, "tel/topic", "k1", []byte("payload")))
	_, _, found, err := nA.Get(ctx, transport.ScopeRegion, "tel/ns", "k1", &transport.GetOptions{PreferredPeer: "tel-b"})
	require.NoError(t, err)
	require.True(t, found)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return opCounts["handshake:ok"] >= 1 &&
			opCounts["push:ok"] >= 1 &&
			opCounts["store_get:ok"] >= 1 &&
			opDurations["push:ok"] > 0 &&
			peerEvents["admitted"] >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// Kill pod B and send pushes to trip the breaker -> must emit push:error + breaker_open + reprobed.
	require.NoError(t, nB.Close())
	for i := 0; i < 4; i++ {
		_ = nA.Publish(ctx, transport.ScopeRegion, "tel/topic", fmt.Sprintf("dead-%d", i), []byte("payload"))
		time.Sleep(15 * time.Millisecond)
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return opCounts["push:error"] >= 2 && peerEvents["breaker_open"] >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// Remove pod B from discovery -> must emit peer removed event.
	discA.Update([]discovery.Peer{nA.Self()})
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return peerEvents["removed"] >= 1
	}, 2*time.Second, 10*time.Millisecond)
}

func TestDirectTransport_TightCallerDeadlineDoesNotTripSharedBreaker(t *testing.T) {
	// RequestTimeout is 60ms and CircuitBreakerThreshold is 2 (from startDirectCluster).
	nodes, _ := startDirectCluster(t, 2, func(int) string { return "us-east-1" }, "", 60*time.Millisecond)

	var handlerDelay atomic.Int64
	handlerDelay.Store(int64(25 * time.Millisecond))
	nodes[1].RegisterStore("chain/receipts", func(ctx context.Context, _ string) ([]byte, bool, error) {
		select {
		case <-time.After(time.Duration(handlerDelay.Load())):
			return []byte("receipt-blob"), true, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}, nil)

	pushDelivered := make(chan string, 4)
	nodes[1].RegisterTopic("poller/evm/latest", func(_ context.Context, msg transport.Message) {
		pushDelivered <- msg.Key
	})

	// 1. Repeated tight 5ms caller-context deadlines must NOT trip the shared peer breaker.
	for i := 0; i < 4; i++ {
		tightCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		_, _, found, err := nodes[0].Get(tightCtx, transport.ScopeRegion, "chain/receipts", "k1", nil)
		cancel()
		require.NoError(t, err)
		require.False(t, found)
	}
	// 2. Repeated tight GetOptions.Timeout (< RequestTimeout) must also NOT trip the breaker.
	for i := 0; i < 4; i++ {
		_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "k1", &transport.GetOptions{
			Timeout: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		require.False(t, found)
	}
	require.Equal(t, 0, nodes[0].Breaker().OpenCount(time.Now()), "tight caller store_get deadlines must never open the shared peer circuit breaker")

	// 3. Head push over the same peer remains completely unaffected.
	require.NoError(t, nodes[0].Publish(context.Background(), transport.ScopeRegion, "poller/evm/latest", "k-head", []byte("h1")))
	select {
	case got := <-pushDelivered:
		require.Equal(t, "k-head", got)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected head push delivery without breaker interference")
	}

	// 4. Genuine transport-level timeout past RequestTimeout (120ms > 60ms) MUST still open the breaker.
	handlerDelay.Store(int64(120 * time.Millisecond))
	for i := 0; i < 2; i++ {
		_, _, found, err := nodes[0].Get(context.Background(), transport.ScopeRegion, "chain/receipts", "k1", nil)
		require.NoError(t, err)
		require.False(t, found)
	}
	require.Equal(t, 1, nodes[0].Breaker().OpenCount(time.Now()), "genuine peer timeout exceeding RequestTimeout must still trip circuit breaker")
}

func TestDirectTransport_TightCallerDeadlineDoesNotReprobePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discA := discovery.NewStaticDiscoverer(nil)
	discB := discovery.NewStaticDiscoverer(nil)

	var mu sync.Mutex
	peerEvents := map[string]int{}
	opCounts := map[string]int{}

	nA, err := New(Options{
		Self:                    discovery.Peer{ID: "reprobe-a", Region: "us-east-1"},
		Listen:                  "127.0.0.1:0",
		Discoverer:              discA,
		RequestTimeout:          60 * time.Millisecond,
		CircuitBreakerThreshold: 2,
		CircuitBreakerCooldown:  5 * time.Second,
		OnTransportOp: func(op, outcome string, _ time.Duration) {
			mu.Lock()
			opCounts[op+":"+outcome]++
			mu.Unlock()
		},
		OnPeerEvent: func(event string) {
			mu.Lock()
			peerEvents[event]++
			mu.Unlock()
		},
	})
	require.NoError(t, err)
	nB, err := New(Options{
		Self:           discovery.Peer{ID: "reprobe-b", Region: "us-east-1"},
		Listen:         "127.0.0.1:0",
		Discoverer:     discB,
		RequestTimeout: 60 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, nA.Start(ctx))
	require.NoError(t, nB.Start(ctx))
	defer nA.Close()
	defer nB.Close()

	peers := []discovery.Peer{nA.Self(), nB.Self()}
	discA.Update(peers)
	discB.Update(peers)
	require.Eventually(t, func() bool {
		return len(nA.Peers(transport.ScopeRegion)) == 1
	}, time.Second, 5*time.Millisecond)

	var handlerDelay atomic.Int64
	handlerDelay.Store(int64(25 * time.Millisecond))
	nB.RegisterStore("chain/receipts", func(sctx context.Context, _ string) ([]byte, bool, error) {
		select {
		case <-time.After(time.Duration(handlerDelay.Load())):
			return []byte("receipt-blob"), true, nil
		case <-sctx.Done():
			return nil, false, sctx.Err()
		}
	}, nil)

	mu.Lock()
	handshakesBefore := opCounts["handshake:ok"]
	reprobesBefore := peerEvents["reprobed"]
	mu.Unlock()

	// Tight caller context deadlines (5ms < 60ms RequestTimeout) and tight GetOptions.Timeout
	// must NOT emit reprobed events or extra /mesh/v1/info handshakes.
	for i := 0; i < 4; i++ {
		tightCtx, tcancel := context.WithTimeout(ctx, 5*time.Millisecond)
		_, _, found, gerr := nA.Get(tightCtx, transport.ScopeRegion, "chain/receipts", "k1", nil)
		tcancel()
		require.NoError(t, gerr)
		require.False(t, found)

		_, _, found, gerr = nA.Get(ctx, transport.ScopeRegion, "chain/receipts", "k1", &transport.GetOptions{
			Timeout: 5 * time.Millisecond,
		})
		require.NoError(t, gerr)
		require.False(t, found)
	}
	time.Sleep(40 * time.Millisecond)

	mu.Lock()
	require.Equal(t, reprobesBefore, peerEvents["reprobed"], "caller-bounded store_get timeouts must not trigger peer reprobe")
	require.Equal(t, handshakesBefore, opCounts["handshake:ok"], "caller-bounded store_get timeouts must not trigger extra peer handshakes")
	require.Equal(t, 0, peerEvents["breaker_open"])
	mu.Unlock()

	// Genuine peer timeout exceeding RequestTimeout (120ms > 60ms) with an uncanceled caller
	// context MUST still reprobe and open the breaker.
	handlerDelay.Store(int64(120 * time.Millisecond))
	for i := 0; i < 2; i++ {
		_, _, found, gerr := nA.Get(ctx, transport.ScopeRegion, "chain/receipts", "k1", nil)
		require.NoError(t, gerr)
		require.False(t, found)
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return peerEvents["reprobed"] > reprobesBefore && peerEvents["breaker_open"] >= 1
	}, time.Second, 10*time.Millisecond, "genuine peer timeout must still trigger reprobe and circuit breaker")
}
