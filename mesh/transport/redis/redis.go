package redistransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog"
)

const (
	defaultKeyPrefix     = "erpc:mesh:v1"
	defaultMaxPushBytes  = 65536
	defaultMaxStoreBytes = 16 << 20
	redisEncodingRaw     = byte(0x00)
	redisEncodingZstd    = byte(0x01)
)

// Backend is the minimal Redis surface required by the Redis mesh transport.
// *data.RedisConnector implements this interface directly.
type Backend interface {
	Get(ctx context.Context, index, partitionKey, rangeKey string, metadata interface{}) ([]byte, error)
	Set(ctx context.Context, partitionKey, rangeKey string, value []byte, ttl *time.Duration) error
	PublishRaw(ctx context.Context, channel string, payload []byte) error
	SubscribeRaw(ctx context.Context, channel string) (<-chan []byte, func(), error)
	TryAcquireHeadLease(ctx context.Context, key string, owner string, ttl time.Duration) (bool, error)
}

var _ Backend = (*data.RedisConnector)(nil)

// Options configures the Redis fallback mesh transport.
type Options struct {
	Self          discovery.Peer
	Backend       Backend
	KeyPrefix     string
	RequestTimeout time.Duration
	MaxPushBytes  int
	MaxStoreBytes int
	Logger        *zerolog.Logger
}

// RedisTransport adapts a Redis backend to transport.Transport so deployments
// that cannot connect instances directly can run the exact same generic mesh
// pipelines over Redis with zero domain-code changes.
type RedisTransport struct {
	opts   Options
	logger zerolog.Logger
	zenc   *zstd.Encoder
	zdec   *zstd.Decoder

	started   atomic.Bool
	closed    atomic.Bool
	runCtx    context.Context
	runCancel context.CancelFunc
	wg        sync.WaitGroup

	mu         sync.RWMutex
	topics     map[string][]transport.TopicHandler
	subscribed map[string]func()
	stores     map[string]storePair
}

type storePair struct {
	getter transport.StoreGetter
	putter transport.StorePutter
}

func New(opts Options) (*RedisTransport, error) {
	if opts.Backend == nil {
		return nil, errors.New("redis mesh transport requires backend")
	}
	if opts.KeyPrefix == "" {
		opts.KeyPrefix = defaultKeyPrefix
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = 25 * time.Millisecond
	}
	if opts.MaxPushBytes <= 0 {
		opts.MaxPushBytes = defaultMaxPushBytes
	}
	if opts.MaxStoreBytes <= 0 {
		opts.MaxStoreBytes = defaultMaxStoreBytes
	}
	zenc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(2),
		zstd.WithWindowSize(256<<10),
	)
	if err != nil {
		return nil, err
	}
	zdec, err := zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(2),
		zstd.WithDecoderLowmem(true),
	)
	if err != nil {
		_ = zenc.Close()
		return nil, err
	}
	lg := zerolog.Nop()
	if opts.Logger != nil {
		lg = opts.Logger.With().Str("component", "meshRedis").Logger()
	}
	opts.Self.Ready = true
	return &RedisTransport{
		opts:       opts,
		logger:     lg,
		zenc:       zenc,
		zdec:       zdec,
		topics:     make(map[string][]transport.TopicHandler),
		subscribed: make(map[string]func()),
		stores:     make(map[string]storePair),
	}, nil
}

func (r *RedisTransport) Start(ctx context.Context) error {
	if !r.started.CompareAndSwap(false, true) {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.runCtx = runCtx
	r.runCancel = cancel

	r.mu.Lock()
	topicNames := make([]string, 0, len(r.topics))
	for t := range r.topics {
		topicNames = append(topicNames, t)
	}
	r.mu.Unlock()

	for _, topic := range topicNames {
		r.ensureTopicSubscription(topic)
	}
	return nil
}

func (r *RedisTransport) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	if r.runCancel != nil {
		r.runCancel()
	}
	r.mu.Lock()
	cleanups := make([]func(), 0, len(r.subscribed))
	for k, fn := range r.subscribed {
		if fn != nil {
			cleanups = append(cleanups, fn)
		}
		delete(r.subscribed, k)
	}
	r.mu.Unlock()
	for _, fn := range cleanups {
		fn()
	}
	r.wg.Wait()
	_ = r.zenc.Close()
	r.zdec.Close()
	return nil
}

func (r *RedisTransport) Self() discovery.Peer {
	return r.opts.Self.Clone()
}

func (r *RedisTransport) Peers(_ transport.Scope) []discovery.Peer {
	// Redis acts as a shared broker rather than direct peer connections.
	return nil
}

func (r *RedisTransport) topicChannel(scope transport.Scope, topic string) string {
	scope = transport.NormalizeScope(scope)
	if scope == transport.ScopeRegion && r.opts.Self.Region != "" {
		return fmt.Sprintf("%s:topic:%s:%s:%s", r.opts.KeyPrefix, scope, r.opts.Self.Region, topic)
	}
	return fmt.Sprintf("%s:topic:%s:%s", r.opts.KeyPrefix, scope, topic)
}

func (r *RedisTransport) RegisterTopic(topic string, handler transport.TopicHandler) {
	if topic == "" || handler == nil {
		return
	}
	r.mu.Lock()
	r.topics[topic] = append(r.topics[topic], handler)
	started := r.started.Load()
	r.mu.Unlock()

	if started && !r.closed.Load() {
		r.ensureTopicSubscription(topic)
	}
}

func (r *RedisTransport) ensureTopicSubscription(topic string) {
	for _, scope := range []transport.Scope{transport.ScopeRegion, transport.ScopeGlobal} {
		chName := r.topicChannel(scope, topic)
		r.mu.Lock()
		if _, exists := r.subscribed[chName]; exists || r.closed.Load() {
			r.mu.Unlock()
			continue
		}
		r.subscribed[chName] = nil
		r.mu.Unlock()

		r.wg.Add(1)
		go r.watchChannel(chName, topic)
	}
}

func (r *RedisTransport) watchChannel(channel, topic string) {
	defer r.wg.Done()
	for r.runCtx.Err() == nil && !r.closed.Load() {
		ch, cleanup, err := r.opts.Backend.SubscribeRaw(r.runCtx, channel)
		if err != nil {
			select {
			case <-r.runCtx.Done():
				return
			case <-time.After(time.Second):
				continue
			}
		}
		r.mu.Lock()
		if r.closed.Load() {
			r.mu.Unlock()
			cleanup()
			return
		}
		r.subscribed[channel] = cleanup
		r.mu.Unlock()

		for raw := range ch {
			var msg transport.Message
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg.Sender == r.opts.Self.ID {
				continue
			}
			r.mu.RLock()
			handlers := append([]transport.TopicHandler(nil), r.topics[topic]...)
			r.mu.RUnlock()
			for _, h := range handlers {
				h(r.runCtx, msg)
			}
		}
		cleanup()
		if r.runCtx.Err() != nil || r.closed.Load() {
			return
		}
		select {
		case <-r.runCtx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (r *RedisTransport) Publish(ctx context.Context, scope transport.Scope, topic, key string, payload []byte) error {
	if r.closed.Load() {
		return errors.New("redis mesh transport closed")
	}
	if len(payload) > r.opts.MaxPushBytes {
		return fmt.Errorf("mesh push payload %d exceeds limit %d", len(payload), r.opts.MaxPushBytes)
	}
	msg := transport.Message{
		Topic:   topic,
		Key:     key,
		Sender:  r.opts.Self.ID,
		Region:  r.opts.Self.Region,
		SentAt:  time.Now().UnixNano(),
		Payload: payload,
	}
	wire, err := json.Marshal(&msg)
	if err != nil {
		return err
	}
	return r.opts.Backend.PublishRaw(ctx, r.topicChannel(scope, topic), wire)
}

func (r *RedisTransport) RegisterStore(namespace string, getter transport.StoreGetter, putter transport.StorePutter) {
	if namespace == "" {
		return
	}
	r.mu.Lock()
	r.stores[namespace] = storePair{getter: getter, putter: putter}
	r.mu.Unlock()
}

func (r *RedisTransport) kvPartition(scope transport.Scope, namespace string) string {
	scope = transport.NormalizeScope(scope)
	if scope == transport.ScopeRegion && r.opts.Self.Region != "" {
		return fmt.Sprintf("%s:kv:%s:%s:%s", r.opts.KeyPrefix, scope, r.opts.Self.Region, namespace)
	}
	return fmt.Sprintf("%s:kv:%s:%s", r.opts.KeyPrefix, scope, namespace)
}

func (r *RedisTransport) Get(ctx context.Context, scope transport.Scope, namespace, key string, opts *transport.GetOptions) ([]byte, string, bool, error) {
	if r.closed.Load() {
		return nil, "", false, nil
	}
	timeout := r.opts.RequestTimeout
	if opts != nil && opts.Timeout > 0 {
		timeout = opts.Timeout
	}
	gctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := r.opts.Backend.Get(gctx, data.ConnectorMainIndex, r.kvPartition(scope, namespace), key, nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return nil, "", false, nil
		}
		return nil, "", false, nil
	}
	if len(raw) == 0 {
		return nil, "", false, nil
	}
	switch raw[0] {
	case redisEncodingRaw:
		val := raw[1:]
		if len(val) > r.opts.MaxStoreBytes {
			return nil, "", false, nil
		}
		return val, "redis", true, nil
	case redisEncodingZstd:
		dec, derr := transport.DecodeZstdBounded(raw[1:], int64(r.opts.MaxStoreBytes))
		if derr != nil {
			return nil, "", false, nil
		}
		return dec, "redis", true, nil
	default:
		return nil, "", false, nil
	}
}

func (r *RedisTransport) Put(ctx context.Context, scope transport.Scope, namespace, key string, val []byte, ttl time.Duration) error {
	if r.closed.Load() {
		return nil
	}
	if len(val) > r.opts.MaxStoreBytes {
		return fmt.Errorf("mesh store payload %d exceeds limit %d", len(val), r.opts.MaxStoreBytes)
	}
	var body []byte
	if len(val) >= 512 {
		comp := r.zenc.EncodeAll(val, nil)
		body = make([]byte, 1+len(comp))
		body[0] = redisEncodingZstd
		copy(body[1:], comp)
	} else {
		body = make([]byte, 1+len(val))
		body[0] = redisEncodingRaw
		copy(body[1:], val)
	}
	var ttlPtr *time.Duration
	if ttl > 0 {
		t := ttl
		ttlPtr = &t
	}
	return r.opts.Backend.Set(ctx, r.kvPartition(scope, namespace), key, body, ttlPtr)
}

func (r *RedisTransport) Owner(_ transport.Scope, _ string) (discovery.Peer, bool) {
	// Redis leases are dynamic (SET NX PX); callers should use TryAcquireLease.
	return r.Self(), true
}

func (r *RedisTransport) TryAcquireLease(ctx context.Context, scope transport.Scope, key string, ttl time.Duration) (bool, error) {
	if r.closed.Load() {
		return false, nil
	}
	scope = transport.NormalizeScope(scope)
	leaseKey := fmt.Sprintf("%s:lease:%s:%s", r.opts.KeyPrefix, scope, key)
	if scope == transport.ScopeRegion && r.opts.Self.Region != "" {
		leaseKey = fmt.Sprintf("%s:lease:%s:%s:%s", r.opts.KeyPrefix, scope, r.opts.Self.Region, key)
	}
	return r.opts.Backend.TryAcquireHeadLease(ctx, leaseKey, r.opts.Self.ID, ttl)
}
