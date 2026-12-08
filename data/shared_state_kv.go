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

const (
	sharedKVRangeKey       = "v"
	defaultLocalKVMaxItems = 100_000
	defaultLocalKVMaxBytes = int64(64 * 1024 * 1024)
)

type valueExpirer interface {
	Expire(ctx context.Context, partitionKey, rangeKey string, ttl time.Duration) (bool, error)
}

type valueCompareAndSetter interface {
	CompareAndSet(ctx context.Context, partitionKey, rangeKey string, expectedOld, newValue []byte, ttl time.Duration, lock DistributedLock) (bool, error)
}

type valueCompareAndDeleter interface {
	CompareAndDelete(ctx context.Context, partitionKey, rangeKey string, expectedOld []byte, lock DistributedLock) (bool, error)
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
	_, isMem := unwrapConnector(r.connector).(*MemoryConnector)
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
		return r.ensureLocalKV().set(fkey, value, ttl)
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
	if exp, ok := unwrapConnector(r.connector).(valueExpirer); ok {
		return exp.Expire(ctx, fkey, sharedKVRangeKey, ttl)
	}
	return false, ErrUnsupportedAtomicKV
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
		return r.ensureLocalKV().compareAndSet(ctx, fkey, expectedOld, newValue, ttl, lock)
	}
	if cas, ok := r.connector.(valueCompareAndSetter); ok {
		return cas.CompareAndSet(ctx, fkey, sharedKVRangeKey, expectedOld, newValue, ttl, lock)
	}
	if cas, ok := unwrapConnector(r.connector).(valueCompareAndSetter); ok {
		return cas.CompareAndSet(ctx, fkey, sharedKVRangeKey, expectedOld, newValue, ttl, lock)
	}
	return false, ErrUnsupportedAtomicKV
}

func (r *sharedStateRegistry) CompareAndDeleteValue(
	ctx context.Context,
	key string,
	expectedOld []byte,
	lock DistributedLock,
) (bool, error) {
	fkey := r.namespacedKey(key)
	if r.useLocalKV() {
		return r.ensureLocalKV().compareAndDelete(ctx, fkey, expectedOld, lock)
	}
	if cad, ok := r.connector.(valueCompareAndDeleter); ok {
		return cad.CompareAndDelete(ctx, fkey, sharedKVRangeKey, expectedOld, lock)
	}
	if cad, ok := unwrapConnector(r.connector).(valueCompareAndDeleter); ok {
		return cad.CompareAndDelete(ctx, fkey, sharedKVRangeKey, expectedOld, lock)
	}
	return false, ErrUnsupportedAtomicKV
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

// localEphemeralStore provides strongly-consistent, TTL-expiring, capacity-bounded
// KV storage and ref-counted lease-fenced per-key locking for single-process
// (memory driver) shared state. Unlike Ristretto (MemoryConnector), writes are
// immediately visible and never probabilistically dropped, capacity limits are
// enforced explicitly via ErrSharedStateCapacityExceeded, and per-key locks are
// reclaimed once unlocked so ephemeral keys never leak memory.
type localEphemeralStore struct {
	mu            sync.Mutex
	entries       map[string]localKVEntry
	locks         map[string]*localRefLock
	totalBytes    int64
	maxItems      int
	maxTotalBytes int64
	nextToken     uint64
	lastSweep     time.Time
	nextExpiry    time.Time
	sweepCount    uint64
	now           func() time.Time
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
	return newLocalEphemeralStoreWithLimits(defaultLocalKVMaxItems, defaultLocalKVMaxBytes)
}

func newLocalEphemeralStoreWithLimits(maxItems int, maxTotalBytes int64) *localEphemeralStore {
	if maxItems <= 0 {
		maxItems = defaultLocalKVMaxItems
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = defaultLocalKVMaxBytes
	}
	return &localEphemeralStore{
		entries:       make(map[string]localKVEntry),
		locks:         make(map[string]*localRefLock),
		maxItems:      maxItems,
		maxTotalBytes: maxTotalBytes,
		now:           time.Now,
	}
}

func localKVEntryBytes(key string, val []byte) int64 {
	return int64(len(key) + len(val))
}

func (s *localEphemeralStore) sweepExpiredLocked(now time.Time) {
	var minExp time.Time
	for k, e := range s.entries {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			s.totalBytes -= localKVEntryBytes(k, e.value)
			delete(s.entries, k)
			continue
		}
		if !e.expiresAt.IsZero() && (minExp.IsZero() || e.expiresAt.Before(minExp)) {
			minExp = e.expiresAt
		}
	}
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
	s.nextExpiry = minExp
	s.lastSweep = now
	s.sweepCount++
}

func (s *localEphemeralStore) recordExpiryLocked(exp time.Time) {
	if !exp.IsZero() && (s.nextExpiry.IsZero() || exp.Before(s.nextExpiry)) {
		s.nextExpiry = exp
	}
}

func (s *localEphemeralStore) hasPotentiallyExpiredLocked(now time.Time) bool {
	return !s.nextExpiry.IsZero() && !now.Before(s.nextExpiry)
}

func (s *localEphemeralStore) deleteEntryLocked(key string, entry localKVEntry) {
	s.totalBytes -= localKVEntryBytes(key, entry.value)
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
	delete(s.entries, key)
}

func (s *localEphemeralStore) checkAdmissionLocked(now time.Time, key string, newVal []byte) error {
	var oldBytes int64
	itemDelta := 1
	if existing, ok := s.entries[key]; ok {
		if !existing.expiresAt.IsZero() && !now.Before(existing.expiresAt) {
			s.deleteEntryLocked(key, existing)
		} else {
			oldBytes = localKVEntryBytes(key, existing.value)
			itemDelta = 0
		}
	}
	byteDelta := localKVEntryBytes(key, newVal) - oldBytes
	if (s.maxItems > 0 && len(s.entries)+itemDelta > s.maxItems) ||
		(s.maxTotalBytes > 0 && s.totalBytes+byteDelta > s.maxTotalBytes) {
		if !s.hasPotentiallyExpiredLocked(now) {
			return ErrSharedStateCapacityExceeded
		}
		s.sweepExpiredLocked(now)
		// Recompute after sweep in case key itself was untouched while expired siblings freed room.
		oldBytes = 0
		itemDelta = 1
		if existing, ok := s.entries[key]; ok {
			oldBytes = localKVEntryBytes(key, existing.value)
			itemDelta = 0
		}
		byteDelta = localKVEntryBytes(key, newVal) - oldBytes
		if (s.maxItems > 0 && len(s.entries)+itemDelta > s.maxItems) ||
			(s.maxTotalBytes > 0 && s.totalBytes+byteDelta > s.maxTotalBytes) {
			return ErrSharedStateCapacityExceeded
		}
	}
	return nil
}

func (s *localEphemeralStore) putEntryLocked(key string, cp []byte, exp time.Time) {
	if existing, ok := s.entries[key]; ok {
		s.totalBytes -= localKVEntryBytes(key, existing.value)
	}
	s.entries[key] = localKVEntry{value: cp, expiresAt: exp}
	s.totalBytes += localKVEntryBytes(key, cp)
	if s.totalBytes < 0 {
		s.totalBytes = 0
	}
	s.recordExpiryLocked(exp)
}

func (s *localEphemeralStore) get(key string) ([]byte, error) {
	s.mu.Lock()
	now := s.now()
	entry, ok := s.entries[key]
	if !ok {
		s.mu.Unlock()
		return nil, common.NewErrRecordNotFound(key, sharedKVRangeKey, MemoryDriverName)
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		s.deleteEntryLocked(key, entry)
		s.mu.Unlock()
		return nil, common.NewErrRecordNotFound(key, sharedKVRangeKey, MemoryDriverName)
	}
	out := make([]byte, len(entry.value))
	copy(out, entry.value)
	s.mu.Unlock()
	return out, nil
}

func (s *localEphemeralStore) set(key string, value []byte, ttl time.Duration) error {
	cp := make([]byte, len(value))
	copy(cp, value)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}

	if now.Sub(s.lastSweep) >= localKVSweepInterval && len(s.entries) > 0 && s.hasPotentiallyExpiredLocked(now) {
		s.sweepExpiredLocked(now)
	}
	if err := s.checkAdmissionLocked(now, key, cp); err != nil {
		return err
	}
	s.putEntryLocked(key, cp, exp)
	return nil
}

func (s *localEphemeralStore) touch(key string, ttl time.Duration) bool {
	if ttl <= 0 {
		return false
	}
	s.mu.Lock()
	now := s.now()
	entry, ok := s.entries[key]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		s.deleteEntryLocked(key, entry)
		s.mu.Unlock()
		return false
	}
	entry.expiresAt = now.Add(ttl)
	s.entries[key] = entry
	s.recordExpiryLocked(entry.expiresAt)
	s.mu.Unlock()
	return true
}

func (s *localEphemeralStore) compareAndSet(
	ctx context.Context,
	key string,
	expectedOld, newValue []byte,
	ttl time.Duration,
	lock DistributedLock,
) (bool, error) {
	cp := make([]byte, len(newValue))
	copy(cp, newValue)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}

	entry, ok := s.entries[key]
	if ok && (entry.expiresAt.IsZero() || now.Before(entry.expiresAt)) && bytes.Equal(entry.value, newValue) {
		return true, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}

	if lock != nil && !lock.IsNil() {
		ll, ok := lock.(*localKeyLock)
		if !ok || ll.rl == nil || ll.key != key || ll.unlocked.Load() {
			return false, ErrLockFenceLost
		}
		if ll.rl.holderToken != ll.token || (!ll.rl.expiresAt.IsZero() && !now.Before(ll.rl.expiresAt)) {
			return false, ErrLockFenceLost
		}
	}

	if !ok {
		return false, nil
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		s.deleteEntryLocked(key, entry)
		return false, nil
	}
	if !bytes.Equal(entry.value, expectedOld) {
		return false, nil
	}
	if err := s.checkAdmissionLocked(now, key, cp); err != nil {
		return false, err
	}
	s.putEntryLocked(key, cp, exp)
	return true, nil
}

func (s *localEphemeralStore) compareAndDelete(
	ctx context.Context,
	key string,
	expectedOld []byte,
	lock DistributedLock,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	now := s.now()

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
		s.deleteEntryLocked(key, entry)
		return false, nil
	}
	if !bytes.Equal(entry.value, expectedOld) {
		return false, nil
	}
	s.deleteEntryLocked(key, entry)
	return true, nil
}

func (s *localEphemeralStore) delete(key string) {
	s.mu.Lock()
	if entry, ok := s.entries[key]; ok {
		s.deleteEntryLocked(key, entry)
	}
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
