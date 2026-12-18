package data

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
)

// subscriberChannel wraps the delivery channel with a done signal, closed
// once, so senders never need a lock or risk sending on a closed channel.
type subscriberChannel struct {
	ch        chan CounterInt64State
	done      chan struct{}
	closeOnce sync.Once
}

// close marks the subscriber as gone. It is idempotent and leaves ch open.
func (sc *subscriberChannel) close() {
	sc.closeOnce.Do(func() { close(sc.done) })
}

// sendKeepLatest delivers value without blocking: when the buffer is full,
// the fresher of the buffered and new value (by UpdatedAt) is kept, so a
// monotonic counter never loses its newest value to a slow consumer.
func (sc *subscriberChannel) sendKeepLatest(value CounterInt64State) {
	for {
		select {
		case sc.ch <- value:
			return
		case <-sc.done:
			return
		default:
		}
		// Buffer full: drain it and retry with whichever value is fresher.
		select {
		case queued := <-sc.ch:
			if queued.UpdatedAt > value.UpdatedAt {
				value = queued
			}
		case <-sc.done:
			return
		default:
			// A consumer drained it concurrently; retry.
		}
	}
}

type headSubscriberChannel struct {
	ch        chan SharedHeadState
	done      chan struct{}
	closeOnce sync.Once
}

// headSubscriberBuffer holds a few heads, so a leader's head that a newer
// fallback head overtook still reaches the subscriber when both land back to
// back. A full buffer still keeps the newest.
const headSubscriberBuffer = 4

func newHeadSubscriberChannel() *headSubscriberChannel {
	return &headSubscriberChannel{
		ch:   make(chan SharedHeadState, headSubscriberBuffer),
		done: make(chan struct{}),
	}
}

func (sc *headSubscriberChannel) close() {
	sc.closeOnce.Do(func() { close(sc.done) })
}

func (sc *headSubscriberChannel) sendKeepLatest(value SharedHeadState) {
	for {
		select {
		case sc.ch <- value:
			return
		case <-sc.done:
			return
		default:
		}
		select {
		case queued := <-sc.ch:
			if queued.SentAt > value.SentAt {
				value = queued
			}
		case <-sc.done:
			return
		default:
		}
	}
}

// RedisPubSubManager is a self-healing manager for Redis pubsub subscriptions.
// Key design principles:
// - Transparent reconnection - subscribers never see disconnections
// - Self-healing message loop that reconnects automatically
// - Copy-on-write pattern for subscriber management
// - Zero disruption to active subscribers during reconnection
type RedisPubSubManager struct {
	connector       *RedisConnector // Reference to get current client
	logger          *zerolog.Logger
	appCtx          context.Context
	cancel          context.CancelFunc
	pubsub          *redis.PubSub
	subscribers     sync.Map     // map[string][]*subscriberChannel - NEVER cleared
	headSubscribers sync.Map     // map[string][]*headSubscriberChannel - NEVER cleared
	mu              sync.RWMutex // Protects pubsub operations
	running         atomic.Bool
	pollInterval    time.Duration
}

// NewRedisPubSubManager creates a new centralized pubsub manager
func NewRedisPubSubManager(
	appCtx context.Context,
	logger *zerolog.Logger,
	connector *RedisConnector,
) *RedisPubSubManager {
	lg := logger.With().Str("component", "redisPubSubManager").Logger()

	m := &RedisPubSubManager{
		connector:    connector,
		logger:       &lg,
		appCtx:       appCtx,
		pollInterval: 5 * time.Minute,
	}

	// Start immediately - if it fails, Subscribe will retry
	if err := m.start(); err != nil {
		m.logger.Error().Err(err).Msg("failed to start pubsub manager on creation")
		// Don't fail construction - let Subscribe handle retries
	}

	// Stop the manager when the context is done
	go func() {
		<-appCtx.Done()
		m.stop()
	}()

	return m
}

// start initializes the pubsub subscription and starts listening
// This is now an internal method - external callers just use Subscribe
func (m *RedisPubSubManager) start() error {
	// Check if already running
	if !m.running.CompareAndSwap(false, true) {
		return nil // Already running
	}

	// Initial connection attempt
	if err := m.reconnectPubSub(); err != nil {
		m.running.Store(false)
		return err
	}

	// Start the goroutines
	go m.messageLoop()
	go m.pollingLoop()

	return nil
}

// stop gracefully shuts down the pubsub manager
// This is called automatically when the app context is closing
func (m *RedisPubSubManager) stop() {
	// Ensure we only stop once
	if !m.running.CompareAndSwap(true, false) {
		return // Already stopped
	}

	// Close pubsub connection
	if m.pubsub != nil {
		if err := m.pubsub.Close(); err != nil {
			m.logger.Warn().Err(err).Msg("error closing pubsub connection")
		}
	}

	// Close all subscriber channels
	m.subscribers.Range(func(key, value interface{}) bool {
		for _, sc := range value.([]*subscriberChannel) {
			sc.close()
		}
		return true
	})
	m.headSubscribers.Range(func(key, value interface{}) bool {
		for _, sc := range value.([]*headSubscriberChannel) {
			sc.close()
		}
		return true
	})

	m.logger.Info().Msg("stopped redis pubsub manager")
}

// reconnectPubSub safely reconnects the pubsub subscription without disrupting subscribers
func (m *RedisPubSubManager) reconnectPubSub() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Close old pubsub if exists
	if m.pubsub != nil {
		if err := m.pubsub.Close(); err != nil {
			m.logger.Debug().Err(err).Msg("error closing old pubsub connection")
		}
		m.pubsub = nil
	}

	// Ensure main client is available and healthy
	client := m.connector.client.Load()
	if client == nil {
		return fmt.Errorf("redis client not available")
	}

	// Test main client health before creating pubsub
	pingCtx, cancel := context.WithTimeout(m.appCtx, 3*time.Second)
	err := client.Ping(pingCtx).Err()
	cancel()

	if err != nil {
		m.logger.Debug().Err(err).Msg("main redis client unhealthy, deferring pubsub reconnection")
		return fmt.Errorf("main redis client unhealthy: %w", err)
	}

	// Create new pubsub subscription for shared counters and optional head mesh
	m.pubsub = client.PSubscribe(m.appCtx, "counter:*", "head:*")

	// Wait for subscription confirmation with timeout (two patterns -> two confirmations)
	confirmCtx, cancelConfirm := context.WithTimeout(m.appCtx, 10*time.Second)
	for range 2 {
		if _, err = m.pubsub.Receive(confirmCtx); err != nil {
			break
		}
	}
	cancelConfirm()

	if err != nil {
		// Clean up failed pubsub
		if m.pubsub != nil {
			_ = m.pubsub.Close()
			m.pubsub = nil
		}
		return fmt.Errorf("failed to subscribe to counter:*/head:* patterns: %w", err)
	}

	m.logger.Info().Msg("pubsub reconnected successfully")

	// Force poll to ensure subscribers get latest values (but don't block)
	go m.pollAllKeys()

	return nil
}

// Subscribe adds a subscription for a specific key
func (m *RedisPubSubManager) Subscribe(key string) (<-chan CounterInt64State, func(), error) {
	// Check if context is done (manager is stopped)
	if m.appCtx.Err() != nil {
		return nil, nil, fmt.Errorf("pubsub manager is stopped")
	}

	// Ensure manager is running
	if !m.running.Load() {
		if err := m.start(); err != nil {
			return nil, nil, fmt.Errorf("failed to start pubsub manager: %w", err)
		}
	}

	sc := &subscriberChannel{
		ch:   make(chan CounterInt64State, 1),
		done: make(chan struct{}),
	}

	// Add the channel to subscribers
	m.addSubscriber(key, sc)

	// Get initial value in background
	go func() {
		if val, ok, err := m.getCurrentValue(m.appCtx, key); err == nil && ok {
			sc.sendKeepLatest(val)
		}
	}()

	// Return cleanup function
	cleanup := func() {
		m.removeSubscriber(key, sc)
		sc.close()
	}

	return sc.ch, cleanup, nil
}

// messageLoop handles incoming pubsub messages with self-healing reconnection
func (m *RedisPubSubManager) messageLoop() {
	defer func() {
		if r := recover(); r != nil {
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
				"redis-pubsub-message-loop",
				"redis-pubsub-manager",
				common.ErrorFingerprint(r),
			).Inc()
			m.logger.Error().
				Interface("panic", r).
				Msg("unexpected panic in Redis pubsub message loop")
		}
		// Mark as not running on exit
		m.running.Store(false)
	}()

	for {
		if err := m.runMessageLoop(); err != nil {
			if m.appCtx.Err() != nil {
				return // Manager is stopping
			}

			// Connection lost - use more graceful reconnection with jitter
			m.logger.Warn().Err(err).Msg("pubsub connection lost, attempting graceful reconnection...")

			retryDelay := time.Second
			maxRetryDelay := 30 * time.Second

			for {
				if m.appCtx.Err() != nil {
					return // Manager is stopping
				}

				// Add jitter to prevent thundering herd
				jitter := time.Duration(rand.Int63n(int64(retryDelay / 2))) // #nosec G404
				actualDelay := retryDelay + jitter

				m.logger.Debug().Dur("delay", actualDelay).Msg("waiting before pubsub reconnection attempt")
				select {
				case <-time.After(actualDelay):
				case <-m.appCtx.Done():
					return
				}

				if err := m.reconnectPubSub(); err != nil {
					m.logger.Error().Err(err).Dur("nextRetryDelay", retryDelay*2).Msg("failed to reconnect pubsub, will retry...")
					// Exponential backoff with max delay
					if retryDelay < maxRetryDelay {
						retryDelay *= 2
					}
					continue
				}

				m.logger.Info().Msg("pubsub reconnected successfully in message loop")
				break
			}
		}
	}
}

// runMessageLoop runs the actual message processing loop
func (m *RedisPubSubManager) runMessageLoop() error {
	m.mu.RLock()
	if m.pubsub == nil {
		m.mu.RUnlock()
		return fmt.Errorf("pubsub not initialized")
	}
	ch := m.pubsub.Channel()
	m.mu.RUnlock()

	for {
		select {
		case <-m.appCtx.Done():
			return nil

		case msg, ok := <-ch:
			if !ok {
				return fmt.Errorf("pubsub channel closed")
			}

			if msg != nil && strings.HasPrefix(msg.Channel, "counter:") {
				key := strings.TrimPrefix(msg.Channel, "counter:")
				if st, ok := parseCounterState(key, []byte(msg.Payload)); ok {
					m.logger.Debug().
						Str("key", key).
						Int64("value", st.Value).
						Int64("updatedAt", st.UpdatedAt).
						Str("updatedBy", st.UpdatedBy).
						Msg("received counter update via pubsub")
					m.notifySubscribers(key, st)
					continue
				}
				m.logger.Debug().
					Str("key", key).
					Str("payload", msg.Payload).
					Msg("failed to parse counter state from pubsub message")
			} else if msg != nil && strings.HasPrefix(msg.Channel, "head:") {
				key := strings.TrimPrefix(msg.Channel, "head:")
				if st, ok := parseSharedHeadState([]byte(msg.Payload)); ok {
					m.notifyHeadSubscribers(key, st)
					continue
				}
				m.logger.Debug().
					Str("key", key).
					Msg("failed to parse shared head state from pubsub message")
			}
		}
	}
}

// pollingLoop periodically polls all subscribed keys
func (m *RedisPubSubManager) pollingLoop() {
	defer func() {
		if r := recover(); r != nil {
			telemetry.MetricUnexpectedPanicTotal.WithLabelValues(
				"redis-pubsub-polling-loop",
				"redis-pubsub-manager",
				common.ErrorFingerprint(r),
			).Inc()
			m.logger.Error().
				Interface("panic", r).
				Msg("unexpected panic in Redis pubsub polling loop")
		}
	}()

	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.appCtx.Done():
			return

		case <-ticker.C:
			m.pollAllKeys()
		}
	}
}

// pollAllKeys polls current values for all subscribed keys
func (m *RedisPubSubManager) pollAllKeys() {
	keys := make([]string, 0)
	m.subscribers.Range(func(key, _ interface{}) bool {
		keys = append(keys, key.(string))
		return true
	})

	if len(keys) > 0 {
		m.logger.Debug().Int("keyCount", len(keys)).Msg("polling counter values")

		for _, key := range keys {
			if val, ok, err := m.getCurrentValue(m.appCtx, key); err == nil && ok {
				m.notifySubscribers(key, val)
			}
		}
	}

	m.headSubscribers.Range(func(k, _ interface{}) bool {
		key := k.(string)
		if st, ok, err := m.getCurrentHeadValue(m.appCtx, key); err == nil && ok {
			m.notifyHeadSubscribers(key, st)
		}
		return true
	})
}

// getCurrentValue fetches the current value of a counter
func (m *RedisPubSubManager) getCurrentValue(ctx context.Context, key string) (CounterInt64State, bool, error) {
	val, err := m.connector.Get(ctx, ConnectorMainIndex, key, "value", nil)
	if err != nil {
		if common.HasErrorCode(err, common.ErrCodeRecordNotFound) {
			return CounterInt64State{}, false, nil
		}
		return CounterInt64State{}, false, err
	}

	st, ok := parseCounterState(key, val)
	return st, ok, nil
}

// addSubscriber adds a channel to the subscribers for a key
// Uses copy-on-write pattern for thread-safety
func (m *RedisPubSubManager) addSubscriber(key string, sc *subscriberChannel) {
	value, _ := m.subscribers.LoadOrStore(key, []*subscriberChannel{})
	existing := value.([]*subscriberChannel)

	// Copy-on-write
	newChannels := make([]*subscriberChannel, len(existing)+1)
	copy(newChannels, existing)
	newChannels[len(existing)] = sc

	m.subscribers.Store(key, newChannels)
}

// removeSubscriber removes a channel from the subscribers for a key
// Uses copy-on-write pattern for thread-safety
func (m *RedisPubSubManager) removeSubscriber(key string, sc *subscriberChannel) {
	value, ok := m.subscribers.Load(key)
	if !ok {
		return
	}

	existing := value.([]*subscriberChannel)

	// Copy-on-write
	newChannels := make([]*subscriberChannel, 0, len(existing)-1)
	for _, c := range existing {
		if c != sc {
			newChannels = append(newChannels, c)
		}
	}

	if len(newChannels) == 0 {
		m.subscribers.Delete(key)
	} else {
		m.subscribers.Store(key, newChannels)
	}
}

// notifySubscribers sends a value to all subscribers of a key
func (m *RedisPubSubManager) notifySubscribers(key string, value CounterInt64State) {
	subsValue, ok := m.subscribers.Load(key)
	if !ok {
		return
	}
	for _, sc := range subsValue.([]*subscriberChannel) {
		sc.sendKeepLatest(value)
	}
}

// SubscribeHead registers a subscriber for Regional Redis Head Mesh broadcasts
// on head:<key> and seeds it with the latest stored snapshot when present.
func (m *RedisPubSubManager) SubscribeHead(key string) (<-chan SharedHeadState, func(), error) {
	if m.appCtx.Err() != nil {
		return nil, nil, fmt.Errorf("pubsub manager is stopped")
	}
	if !m.running.Load() {
		if err := m.start(); err != nil {
			return nil, nil, fmt.Errorf("failed to start pubsub manager: %w", err)
		}
	}

	sc := newHeadSubscriberChannel()
	m.addHeadSubscriber(key, sc)

	go func() {
		if st, ok, err := m.getCurrentHeadValue(m.appCtx, key); err == nil && ok {
			sc.sendKeepLatest(st)
		}
	}()

	cleanup := func() {
		m.removeHeadSubscriber(key, sc)
		sc.close()
	}
	return sc.ch, cleanup, nil
}

func (m *RedisPubSubManager) getCurrentHeadValue(ctx context.Context, key string) (SharedHeadState, bool, error) {
	client := m.connector.client.Load()
	if client == nil {
		return SharedHeadState{}, false, fmt.Errorf("redis client not available")
	}
	gctx, cancel := context.WithTimeout(ctx, m.connector.getTimeout)
	defer cancel()
	val, err := client.Get(gctx, "head:"+key).Bytes()
	if err != nil {
		if err == redis.Nil {
			return SharedHeadState{}, false, nil
		}
		return SharedHeadState{}, false, err
	}
	st, ok := parseSharedHeadState(val)
	return st, ok, nil
}

func (m *RedisPubSubManager) addHeadSubscriber(key string, sc *headSubscriberChannel) {
	value, _ := m.headSubscribers.LoadOrStore(key, []*headSubscriberChannel{})
	existing := value.([]*headSubscriberChannel)
	newChannels := make([]*headSubscriberChannel, len(existing)+1)
	copy(newChannels, existing)
	newChannels[len(existing)] = sc
	m.headSubscribers.Store(key, newChannels)
}

func (m *RedisPubSubManager) removeHeadSubscriber(key string, sc *headSubscriberChannel) {
	value, ok := m.headSubscribers.Load(key)
	if !ok {
		return
	}
	existing := value.([]*headSubscriberChannel)
	newChannels := make([]*headSubscriberChannel, 0, len(existing)-1)
	for _, c := range existing {
		if c != sc {
			newChannels = append(newChannels, c)
		}
	}
	if len(newChannels) == 0 {
		m.headSubscribers.Delete(key)
	} else {
		m.headSubscribers.Store(key, newChannels)
	}
}

func (m *RedisPubSubManager) notifyHeadSubscribers(key string, value SharedHeadState) {
	subsValue, ok := m.headSubscribers.Load(key)
	if !ok {
		return
	}
	for _, sc := range subsValue.([]*headSubscriberChannel) {
		sc.sendKeepLatest(value)
	}
}
