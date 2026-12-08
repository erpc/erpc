package data

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
)

const sharedKVRangeKey = "v"

type valueExpirer interface {
	Expire(ctx context.Context, partitionKey, rangeKey string, ttl time.Duration) (bool, error)
}

type valueCompareAndSetter interface {
	CompareAndSet(ctx context.Context, partitionKey, rangeKey string, expectedOld, newValue []byte, ttl time.Duration, lock DistributedLock) (bool, error)
}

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

func (r *sharedStateRegistry) TouchValue(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		return r.ensureLocalKV().touch(fkey, ttl), nil
	}
	if exp, ok := r.connector.(valueExpirer); ok {
		return exp.Expire(ctx, fkey, sharedKVRangeKey, ttl)
	}
	// Connectors without atomic expiry-only renewal must never rewrite the full
	// record value (which would risk rewinding concurrent cursor advances or
	// resurrecting deleted records).
	return false, nil
}

func (r *sharedStateRegistry) CompareAndSetValue(
	ctx context.Context,
	key string,
	expectedOld, newValue []byte,
	ttl time.Duration,
	lock DistributedLock,
) (bool, error) {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		return r.ensureLocalKV().compareAndSet(fkey, expectedOld, newValue, ttl, lock)
	}
	if cas, ok := r.connector.(valueCompareAndSetter); ok {
		return cas.CompareAndSet(ctx, fkey, sharedKVRangeKey, expectedOld, newValue, ttl, lock)
	}
	// Fallback for non-CAS test/custom connectors: verify current bytes match
	// before writing so deleted or modified records are not blindly overwritten.
	cur, err := r.connector.Get(ctx, ConnectorMainIndex, fkey, sharedKVRangeKey, nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	if !bytes.Equal(cur, expectedOld) {
		return false, nil
	}
	var ttlPtr *time.Duration
	if ttl > 0 {
		t := ttl
		ttlPtr = &t
	}
	if err := r.connector.Set(ctx, fkey, sharedKVRangeKey, newValue, ttlPtr); err != nil {
		return false, err
	}
	return true, nil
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
		return r.ensureLocalKV().lock(ctx, fkey, ttl, wait)
	}
	return r.connector.Lock(ctx, fkey+":lock", ttl, wait)
}

// localEphemeralStore provides strongly-consistent, TTL-expiring KV storage
// and ref-counted lease-fenced per-key locking for single-process (memory driver)
// shared state. Unlike Ristretto (MemoryConnector), writes are immediately visible
// and never probabilistically dropped, and per-key locks are reclaimed once
// unlocked so ephemeral keys (e.g. random filter IDs) never leak memory.
type localEphemeralStore struct {
	mu        sync.Mutex
	entries   map[string]localKVEntry
	locks     map[string]*localRefLock
	nextToken uint64
	lastSweep time.Time
	now       func() time.Time
}

type localKVEntry struct {
	value     []byte
	expiresAt time.Time
}

type localRefLock struct {
	holderToken uint64
	expiresAt   time.Time
	changed     chan struct{}
	refs        int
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

func (s *localEphemeralStore) touch(key string, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	now := s.now()
	s.mu.Lock()
	entry, ok := s.entries[key]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		s.mu.Unlock()
		return false
	}
	entry.expiresAt = now.Add(ttl)
	s.entries[key] = entry
	s.mu.Unlock()
	return true
}

func (s *localEphemeralStore) compareAndSet(
	key string,
	expectedOld, newValue []byte,
	ttl time.Duration,
	lock DistributedLock,
) (bool, error) {
	now := s.now()
	cp := make([]byte, len(newValue))
	copy(cp, newValue)
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if lock != nil && !lock.IsNil() {
		ll, ok := lock.(*localKeyLock)
		if !ok || ll.rl == nil || ll.key != key || ll.unlocked.Load() {
			return false, ErrLockFenceLost
		}
		if ll.rl.holderToken != ll.token || (!ll.rl.expiresAt.IsZero() && !now.Before(ll.rl.expiresAt)) {
			return false, ErrLockFenceLost
		}
	}

	entry, ok := s.entries[key]
	if !ok {
		return false, nil
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		delete(s.entries, key)
		return false, nil
	}
	if !bytes.Equal(entry.value, expectedOld) {
		return false, nil
	}
	s.entries[key] = localKVEntry{value: cp, expiresAt: exp}
	return true, nil
}

func (s *localEphemeralStore) delete(key string) {
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

func (s *localEphemeralStore) lock(ctx context.Context, key string, ttl, wait time.Duration) (DistributedLock, error) {
	s.mu.Lock()
	rl := s.locks[key]
	if rl == nil {
		rl = &localRefLock{changed: make(chan struct{})}
		s.locks[key] = rl
	}
	rl.refs++
	deadline := s.now().Add(wait)

	for {
		now := s.now()
		if rl.holderToken == 0 || (!rl.expiresAt.IsZero() && !now.Before(rl.expiresAt)) {
			s.nextToken++
			tok := s.nextToken
			rl.holderToken = tok
			if ttl > 0 {
				rl.expiresAt = now.Add(ttl)
			} else {
				rl.expiresAt = time.Time{}
			}
			s.mu.Unlock()
			return &localKeyLock{store: s, key: key, rl: rl, token: tok}, nil
		}

		if wait <= 0 || !now.Before(deadline) {
			s.releaseRefLocked(key, rl)
			s.mu.Unlock()
			return nil, fmt.Errorf("lock for key '%s' still held after %v", key, wait)
		}

		waitDur := deadline.Sub(now)
		if !rl.expiresAt.IsZero() {
			if remLease := rl.expiresAt.Sub(now); remLease > 0 && remLease < waitDur {
				waitDur = remLease
			}
		}
		if waitDur <= 0 {
			waitDur = time.Millisecond
		}
		ch := rl.changed
		s.mu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			s.mu.Lock()
			s.releaseRefLocked(key, rl)
			s.mu.Unlock()
			return nil, ctx.Err()
		}

		s.mu.Lock()
	}
}

func (s *localEphemeralStore) releaseRefLocked(key string, rl *localRefLock) {
	rl.refs--
	if rl.refs == 0 && rl.holderToken == 0 && s.locks[key] == rl {
		delete(s.locks, key)
	}
}

type localKeyLock struct {
	store    *localEphemeralStore
	key      string
	rl       *localRefLock
	token    uint64
	unlocked atomic.Bool
}

var _ DistributedLock = (*localKeyLock)(nil)

func (l *localKeyLock) IsNil() bool {
	return l == nil || l.rl == nil || l.token == 0
}

func (l *localKeyLock) Unlock(_ context.Context) error {
	if l == nil || l.rl == nil {
		return nil
	}
	if !l.unlocked.CompareAndSwap(false, true) {
		return nil
	}
	l.store.mu.Lock()
	if l.rl.holderToken == l.token {
		l.rl.holderToken = 0
		l.rl.expiresAt = time.Time{}
		close(l.rl.changed)
		l.rl.changed = make(chan struct{})
	}
	l.store.releaseRefLocked(l.key, l.rl)
	l.store.mu.Unlock()
	return nil
}
