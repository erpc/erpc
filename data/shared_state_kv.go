package data

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
)

const sharedKVRangeKey = "v"

func (r *sharedStateRegistry) namespacedKey(key string) string {
	if r.clusterKey == "" {
		return key
	}
	return r.clusterKey + "/" + key
}

func (r *sharedStateRegistry) useLocalKV() bool {
	if r.localKV != nil {
		return true
	}
	if r.connector == nil {
		return true
	}
	_, isMem := r.connector.(*MemoryConnector)
	return isMem
}

func (r *sharedStateRegistry) ensureLocalKV() *localEphemeralStore {
	if r.localKV != nil {
		return r.localKV
	}
	// Fallback for struct-literal test registries with a nil or memory connector.
	localKVFallbackMu.Lock()
	defer localKVFallbackMu.Unlock()
	if r.localKV == nil {
		r.localKV = newLocalEphemeralStore()
	}
	return r.localKV
}

var localKVFallbackMu sync.Mutex

func (r *sharedStateRegistry) GetValue(ctx context.Context, key string) ([]byte, error) {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		return r.ensureLocalKV().get(fkey)
	}
	val, err := r.connector.Get(ctx, ConnectorMainIndex, fkey, sharedKVRangeKey, nil)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(val))
	copy(out, val)
	return out, nil
}

func (r *sharedStateRegistry) SetValue(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		r.ensureLocalKV().set(fkey, value, ttl)
		return nil
	}
	var ttlPtr *time.Duration
	if ttl > 0 {
		t := ttl
		ttlPtr = &t
	}
	return r.connector.Set(ctx, fkey, sharedKVRangeKey, value, ttlPtr)
}

func (r *sharedStateRegistry) DeleteValue(ctx context.Context, key string) error {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		r.ensureLocalKV().delete(fkey)
		return nil
	}
	err := r.connector.Delete(ctx, fkey, sharedKVRangeKey)
	if err != nil && common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
		return nil
	}
	return err
}

func (r *sharedStateRegistry) LockKey(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error) {
	fkey := r.namespacedKey(key)
	if ttl <= 0 {
		ttl = r.lockTtl
	}
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	if wait <= 0 {
		wait = r.lockMaxWait
	}
	if wait <= 0 {
		wait = 100 * time.Millisecond
	}
	if r.useLocalKV() {
		return r.ensureLocalKV().lock(ctx, fkey, wait)
	}
	return r.connector.Lock(ctx, fkey+":lock", ttl, wait)
}

// localEphemeralStore provides strongly-consistent, TTL-expiring KV storage
// and ref-counted per-key locking for single-process (memory driver) shared
// state. Unlike Ristretto (MemoryConnector), writes are immediately visible
// and never probabilistically dropped, and per-key locks are reclaimed once
// unlocked so ephemeral keys (e.g. random filter IDs) never leak memory.
type localEphemeralStore struct {
	mu        sync.Mutex
	entries   map[string]localKVEntry
	locks     map[string]*localRefLock
	lastSweep time.Time
	now       func() time.Time
}

type localKVEntry struct {
	value     []byte
	expiresAt time.Time
}

type localRefLock struct {
	sem  chan struct{}
	refs int
}

const localKVSweepInterval = 30 * time.Second

func newLocalEphemeralStore() *localEphemeralStore {
	return &localEphemeralStore{
		entries: make(map[string]localKVEntry),
		locks:   make(map[string]*localRefLock),
		now:     time.Now,
	}
}

func (s *localEphemeralStore) get(key string) ([]byte, error) {
	now := s.now()
	s.mu.Lock()
	entry, ok := s.entries[key]
	if !ok {
		s.mu.Unlock()
		return nil, common.NewErrRecordNotFound(key, sharedKVRangeKey, MemoryDriverName)
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		s.mu.Unlock()
		return nil, common.NewErrRecordNotFound(key, sharedKVRangeKey, MemoryDriverName)
	}
	out := make([]byte, len(entry.value))
	copy(out, entry.value)
	s.mu.Unlock()
	return out, nil
}

func (s *localEphemeralStore) set(key string, value []byte, ttl time.Duration) {
	now := s.now()
	cp := make([]byte, len(value))
	copy(cp, value)
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	s.mu.Lock()
	if now.Sub(s.lastSweep) >= localKVSweepInterval && len(s.entries) > 0 {
		for k, e := range s.entries {
			if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
				delete(s.entries, k)
			}
		}
		s.lastSweep = now
	}
	s.entries[key] = localKVEntry{value: cp, expiresAt: exp}
	s.mu.Unlock()
}

func (s *localEphemeralStore) delete(key string) {
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

func (s *localEphemeralStore) lock(ctx context.Context, key string, wait time.Duration) (DistributedLock, error) {
	s.mu.Lock()
	rl := s.locks[key]
	if rl == nil {
		rl = &localRefLock{sem: make(chan struct{}, 1)}
		rl.sem <- struct{}{}
		s.locks[key] = rl
	}
	rl.refs++
	s.mu.Unlock()

	// Fast non-blocking try first.
	select {
	case <-rl.sem:
		return &localKeyLock{store: s, key: key, rl: rl}, nil
	default:
	}

	if wait <= 0 {
		s.releaseRef(key, rl)
		return nil, fmt.Errorf("lock for key '%s' is held", key)
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-rl.sem:
		return &localKeyLock{store: s, key: key, rl: rl}, nil
	case <-ctx.Done():
		s.releaseRef(key, rl)
		return nil, ctx.Err()
	case <-timer.C:
		s.releaseRef(key, rl)
		return nil, fmt.Errorf("lock for key '%s' still held after %v", key, wait)
	}
}

func (s *localEphemeralStore) releaseRef(key string, rl *localRefLock) {
	s.mu.Lock()
	rl.refs--
	if rl.refs == 0 && s.locks[key] == rl {
		delete(s.locks, key)
	}
	s.mu.Unlock()
}

type localKeyLock struct {
	store    *localEphemeralStore
	key      string
	rl       *localRefLock
	unlocked atomic.Bool
}

var _ DistributedLock = (*localKeyLock)(nil)

func (l *localKeyLock) IsNil() bool {
	return l == nil || l.rl == nil
}

func (l *localKeyLock) Unlock(_ context.Context) error {
	if l == nil || l.rl == nil {
		return nil
	}
	if !l.unlocked.CompareAndSwap(false, true) {
		return nil
	}
	l.rl.sem <- struct{}{}
	l.store.releaseRef(l.key, l.rl)
	return nil
}
