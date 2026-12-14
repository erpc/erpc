package redistransport

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

type fakeRedisBackend struct {
	mu      sync.Mutex
	kv      map[string][]byte
	lastTTL map[string]*time.Duration
	subs    map[string][]chan []byte
	leases  map[string]string
}

func newFakeRedisBackend() *fakeRedisBackend {
	return &fakeRedisBackend{
		kv:      make(map[string][]byte),
		lastTTL: make(map[string]*time.Duration),
		subs:    make(map[string][]chan []byte),
		leases:  make(map[string]string),
	}
}

func (f *fakeRedisBackend) Get(_ context.Context, _, part, key string, _ interface{}) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.kv[part+":"+key]
	if !ok {
		return nil, common.NewErrRecordNotFound(part, key, "fake")
	}
	return bytes.Clone(v), nil
}

func (f *fakeRedisBackend) Set(_ context.Context, part, key string, value []byte, ttl *time.Duration) error {
	f.mu.Lock()
	f.kv[part+":"+key] = bytes.Clone(value)
	f.lastTTL[part+":"+key] = ttl
	f.mu.Unlock()
	return nil
}

func (f *fakeRedisBackend) PublishRaw(_ context.Context, channel string, payload []byte) error {
	f.mu.Lock()
	chs := append([]chan []byte(nil), f.subs[channel]...)
	f.mu.Unlock()
	for _, ch := range chs {
		select {
		case ch <- bytes.Clone(payload):
		default:
		}
	}
	return nil
}

func (f *fakeRedisBackend) SubscribeRaw(_ context.Context, channel string) (<-chan []byte, func(), error) {
	ch := make(chan []byte, 32)
	f.mu.Lock()
	f.subs[channel] = append(f.subs[channel], ch)
	f.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			f.mu.Lock()
			list := f.subs[channel]
			for i, c := range list {
				if c == ch {
					f.subs[channel] = append(list[:i], list[i+1:]...)
					break
				}
			}
			f.mu.Unlock()
			close(ch)
		})
	}, nil
}

func (f *fakeRedisBackend) TryAcquireHeadLease(_ context.Context, key, owner string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.leases[key]
	if !ok || cur == owner {
		f.leases[key] = owner
		return true, nil
	}
	return false, nil
}

func TestRedisTransport_TopicStoreAndLease(t *testing.T) {
	backend := newFakeRedisBackend()
	ctx := context.Background()

	t1, err := New(Options{Self: discovery.Peer{ID: "pod-1", Region: "us-east-1"}, Backend: backend})
	require.NoError(t, err)
	t2, err := New(Options{Self: discovery.Peer{ID: "pod-2", Region: "us-east-1"}, Backend: backend})
	require.NoError(t, err)
	require.NoError(t, t1.Start(ctx))
	require.NoError(t, t2.Start(ctx))
	defer t1.Close()
	defer t2.Close()

	got := make(chan string, 1)
	t2.RegisterTopic("poller/evm/latest", func(_ context.Context, msg transport.Message) {
		got <- string(msg.Payload)
	})
	time.Sleep(20 * time.Millisecond)

	require.NoError(t, t1.Publish(ctx, transport.ScopeRegion, "poller/evm/latest", "k1", []byte(`{"n":42}`)))
	select {
	case v := <-got:
		require.Equal(t, `{"n":42}`, v)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for redis topic push")
	}

	// Store Put + Get with zstd round-trip
	big := bytes.Repeat([]byte("receipt-json-entry,"), 80)
	require.NoError(t, t1.Put(ctx, transport.ScopeRegion, "chain/receipts", "evm:1/0xabc", big, time.Minute))
	val, peerID, found, err := t2.Get(ctx, transport.ScopeRegion, "chain/receipts", "evm:1/0xabc", nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "redis", peerID)
	require.Equal(t, big, val)

	// Lease election: pod-1 wins, pod-2 loses.
	w1, err := t1.TryAcquireLease(ctx, transport.ScopeRegion, "up-1", 15*time.Second)
	require.NoError(t, err)
	require.True(t, w1)
	w2, err := t2.TryAcquireLease(ctx, transport.ScopeRegion, "up-1", 15*time.Second)
	require.NoError(t, err)
	require.False(t, w2)

	// Zero TTL preserves non-expiring snapshots (e.g. operator cordon counters) by passing nil TTL.
	require.NoError(t, t1.Put(ctx, transport.ScopeRegion, "shared/kv", "cordon/op|value", []byte("1"), 0))
	backend.mu.Lock()
	gotTTL := backend.lastTTL[t1.kvPartition(transport.ScopeRegion, "shared/kv")+":cordon/op|value"]
	backend.mu.Unlock()
	require.Nil(t, gotTTL, "Put with ttl==0 must pass nil TTL to backend so operator cordons never expire")

	// Small (< 512 bytes) already-zstd-compressed value and raw bytes sharing the zstd magic
	// prefix must round-trip verbatim without accidental double-decompression or miss.
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	defer enc.Close()
	smallZstd := enc.EncodeAll([]byte("hello-small-zstd-payload"), nil)
	require.Less(t, len(smallZstd), 512)
	require.NoError(t, t1.Put(ctx, transport.ScopeRegion, "blobs", "small-zstd", smallZstd, time.Minute))
	gotSmallZstd, _, found, err := t2.Get(ctx, transport.ScopeRegion, "blobs", "small-zstd", nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, smallZstd, gotSmallZstd, "already-compressed payload below 512B must round-trip verbatim")

	fakeMagic := []byte{0x28, 0xb5, 0x2f, 0xfd, 'n', 'o', 't', '-', 'z', 's', 't', 'd'}
	require.NoError(t, t1.Put(ctx, transport.ScopeRegion, "blobs", "fake-magic", fakeMagic, time.Minute))
	gotFakeMagic, _, found, err := t2.Get(ctx, transport.ScopeRegion, "blobs", "fake-magic", nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, fakeMagic, gotFakeMagic, "raw payload starting with zstd magic bytes must round-trip verbatim")
}
