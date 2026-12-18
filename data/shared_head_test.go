package data

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func newTestHeadMeshRegistry(t *testing.T, hub *InMemoryHeadMeshHub, instanceID string, hmCfg *common.HeadMeshConfig) SharedStateRegistry {
	t.Helper()
	ctx := t.Context()
	lg := zerolog.Nop()
	mem, err := NewMemoryConnector(ctx, &lg, "mem-"+instanceID, &common.MemoryConnectorConfig{MaxItems: 1000, MaxTotalSize: "10MB"})
	require.NoError(t, err)
	cfg := &common.SharedStateConfig{
		ClusterKey:      "test-region",
		FallbackTimeout: common.Duration(2 * time.Second),
		LockTtl:         common.Duration(5 * time.Second),
		LockMaxWait:     common.Duration(100 * time.Millisecond),
		UpdateMaxWait:   common.Duration(50 * time.Millisecond),
		HeadMesh:        hmCfg,
	}
	return NewSharedStateRegistryWithConnector(ctx, &lg, cfg, instanceID, hub.NewConnector(ctx, mem))
}

func TestSharedHeadVariable_PubSubAndLease(t *testing.T) {
	ctx := t.Context()
	hub := NewInMemoryHeadMeshHub()
	hmCfg := &common.HeadMeshConfig{
		Enabled:       boolPtr(true),
		KeyPrefix:     "us-west-2",
		LeaseTtl:      common.Duration(15 * time.Second),
		FallbackAfter: common.Duration(2 * time.Second),
	}

	reg1 := newTestHeadMeshRegistry(t, hub, "pod-1", hmCfg).(HeadMeshRegistry)
	reg2 := newTestHeadMeshRegistry(t, hub, "pod-2", hmCfg).(HeadMeshRegistry)

	v1 := reg1.GetSharedHead("latestHead/up-1")
	v2 := reg2.GetSharedHead("latestHead/up-1")
	require.NotNil(t, v1)
	require.NotNil(t, v2)
	t.Cleanup(func() {
		v1.Close()
		v2.Close()
	})

	// Atomic single-leader lease: pod-1 acquires, pod-2 sees false, pod-1 renews true.
	ok1, err := v1.TryAcquireLease(ctx, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, ok1)

	ok2, err := v2.TryAcquireLease(ctx, 5*time.Second)
	require.NoError(t, err)
	assert.False(t, ok2)

	ok1Renew, err := v1.TryAcquireLease(ctx, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, ok1Renew)

	// Publish from pod-1 delivers to pod-2 and ignores self-echo on pod-1.
	var selfHits atomic.Int32
	v1.OnHeader(func(SharedHeadState) { selfHits.Add(1) })

	var mu sync.Mutex
	var got []SharedHeadState
	v2.OnHeader(func(st SharedHeadState) {
		mu.Lock()
		got = append(got, st)
		mu.Unlock()
	})

	now := time.Now()
	raw1 := json.RawMessage(`{"number":"0x64","hash":"0x01","parentHash":"0x00","timestamp":"0x65"}`)
	require.NoError(t, v1.Publish(ctx, SharedHeadState{
		Number:    100,
		Hash:      "0x01",
		RawHeader: raw1,
		SentAt:    now.UnixNano(),
		RecvAt:    now.UnixNano(),
	}, 30*time.Second))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1 && got[0].Number == 100 && got[0].UpdatedBy == "pod-1"
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(0), selfHits.Load(), "publisher must ignore its own echo")

	// Stale SentAt must not regress or re-fire callbacks.
	require.NoError(t, v1.Publish(ctx, SharedHeadState{
		Number:    99,
		Hash:      "0x00",
		RawHeader: raw1,
		SentAt:    now.Add(-time.Second).UnixNano(),
		RecvAt:    now.Add(-time.Second).UnixNano(),
	}, 30*time.Second))
	time.Sleep(25 * time.Millisecond)
	mu.Lock()
	assert.Len(t, got, 1)
	mu.Unlock()

	// A leader head that a newer fallback head overtook, both published back
	// to back while the subscriber is busy, still reaches the callbacks.
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	var hold atomic.Bool
	v2.OnHeader(func(SharedHeadState) {
		if hold.CompareAndSwap(true, false) {
			entered <- struct{}{}
			<-gate
		}
	})
	hold.Store(true) // OnHeader replays the latest head on registration
	require.NoError(t, v1.Publish(ctx, SharedHeadState{
		Number: 100, Hash: "0x01", RawHeader: raw1,
		SentAt: now.Add(5 * time.Millisecond).UnixNano(), RecvAt: now.UnixNano(),
	}, 30*time.Second))
	<-entered // the subscriber is busy with this head
	require.NoError(t, v1.Publish(ctx, SharedHeadState{
		Number: 100, Hash: "0x01", RawHeader: raw1,
		SentAt: now.Add(20 * time.Millisecond).UnixNano(), RecvAt: now.UnixNano(),
	}, 30*time.Second))
	require.NoError(t, v1.Publish(ctx, SharedHeadState{
		Number: 100, Hash: "0x01", RawHeader: raw1,
		SentAt: now.Add(10 * time.Millisecond).UnixNano(), RecvAt: now.UnixNano(), Leader: true,
	}, 30*time.Second))
	close(gate)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 4 && got[3].Leader
	}, 2*time.Second, 5*time.Millisecond, "the overtaken leader head reaches the callbacks")

	// After lease expiry, pod-2 takes over leadership.
	hub.ExpireAllLeases()
	ok2After, err := v2.TryAcquireLease(ctx, 5*time.Second)
	require.NoError(t, err)
	assert.True(t, ok2After)

	// Lease error propagates cleanly so callers fail open.
	hub.SetLeaseError(errors.New("redis down"))
	_, err = v2.TryAcquireLease(ctx, 5*time.Second)
	require.Error(t, err)
	hub.SetLeaseError(nil)
}

func TestSharedHeadVariable_DisabledReturnsNil(t *testing.T) {
	hub := NewInMemoryHeadMeshHub()
	reg := newTestHeadMeshRegistry(t, hub, "pod-disabled", nil).(HeadMeshRegistry)
	assert.Nil(t, reg.GetSharedHead("latestHead/up-1"))

	regFalse := newTestHeadMeshRegistry(t, hub, "pod-false", &common.HeadMeshConfig{Enabled: boolPtr(false)}).(HeadMeshRegistry)
	assert.Nil(t, regFalse.GetSharedHead("latestHead/up-1"))
}
