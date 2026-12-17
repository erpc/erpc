package direct

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/erpc/erpc/mesh/discovery"
	"github.com/erpc/erpc/mesh/transport"
	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog"
)

const (
	defaultListenAddr         = "0.0.0.0:4090"
	defaultRequestTimeout     = 5 * time.Millisecond
	defaultCrossRegionTimeout = 25 * time.Millisecond
	defaultPushTimeout        = 200 * time.Millisecond
	defaultMaxPushBytes       = 65536
	defaultMaxStoreBytes      = 16 << 20 // 16 MiB
	defaultDirectFanoutLimit  = 20
	defaultGossipFanout       = 6
	defaultGossipTTL          = 3
	defaultPushQueueSize      = 256
	defaultDedupCap           = 8192
	zstdCompressThreshold     = 512
)

// Options configures the direct HTTP/2 (h2c or TLS) peer-to-peer transport.
type Options struct {
	Self                    discovery.Peer
	Listen                  string
	Advertise               string
	AuthToken               string
	TLSServerConfig         *tls.Config
	TLSClientConfig         *tls.Config
	Discoverer              discovery.Discoverer
	RequestTimeout          time.Duration
	CrossRegionTimeout      time.Duration
	PushTimeout             time.Duration
	MaxPushBytes            int
	MaxStoreBytes           int
	DirectFanoutLimit       int
	GossipFanout            int
	CircuitBreakerThreshold int
	CircuitBreakerCooldown  time.Duration
	OnTransportOp           func(op, outcome string, dur time.Duration)
	OnPeerEvent             func(event string)
	Logger                  *zerolog.Logger
}

type storeEntry struct {
	getter transport.StoreGetter
	putter transport.StorePutter
}

type peerPushWorker struct {
	peer   discovery.Peer
	ch     chan []byte
	cancel context.CancelFunc
	done   chan struct{}
}

// DirectTransport implements transport.Transport over standard HTTP/2 (h2c or
// TLS). Standard HTTP/2 works transparently through service meshes like Linkerd
// or Istio as well as direct VPC/LAN networking with zero mesh-specific code.
type DirectTransport struct {
	opts    Options
	logger  zerolog.Logger
	breaker *transport.PeerBreaker
	zenc    *zstd.Encoder
	zdec    *zstd.Decoder

	client     *http.Client
	scheme     string
	server     *http.Server
	listener   net.Listener
	selfMu     sync.RWMutex
	self       discovery.Peer
	started    atomic.Bool
	closed     atomic.Bool
	runCtx     context.Context
	runCancel  context.CancelFunc
	wg         sync.WaitGroup
	unsubDisc  func()

	peersMu        sync.RWMutex
	rawPeers       []discovery.Peer            // last snapshot from Discoverer
	enriched       map[string]discovery.Peer   // addr -> enriched Peer from /mesh/v1/info
	probing        map[string]struct{}         // addr -> active /mesh/v1/info retry loop
	peers          []discovery.Peer            // merged remote peers (excluding Self)
	pushWrks       map[string]*peerPushWorker  // addr -> async push worker
	onPeersChanged func()

	handlersMu sync.RWMutex
	topics     map[string][]transport.TopicHandler
	stores     map[string]storeEntry

	dedupMu    sync.Mutex
	dedupSet   map[string]struct{}
	dedupRing  []string
	dedupPos   int
}

func New(opts Options) (*DirectTransport, error) {
	if opts.Listen == "" {
		opts.Listen = defaultListenAddr
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	if opts.CrossRegionTimeout <= 0 {
		opts.CrossRegionTimeout = defaultCrossRegionTimeout
	}
	if opts.PushTimeout <= 0 {
		opts.PushTimeout = defaultPushTimeout
	}
	if opts.MaxPushBytes <= 0 {
		opts.MaxPushBytes = defaultMaxPushBytes
	}
	if opts.MaxStoreBytes <= 0 {
		opts.MaxStoreBytes = defaultMaxStoreBytes
	}
	if opts.DirectFanoutLimit <= 0 {
		opts.DirectFanoutLimit = defaultDirectFanoutLimit
	}
	if opts.GossipFanout <= 0 {
		opts.GossipFanout = defaultGossipFanout
	}

	zenc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(2),
		zstd.WithWindowSize(256<<10),
	)
	if err != nil {
		return nil, fmt.Errorf("init zstd encoder: %w", err)
	}
	zdec, err := zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(2),
		zstd.WithDecoderLowmem(true),
	)
	if err != nil {
		_ = zenc.Close()
		return nil, fmt.Errorf("init zstd decoder: %w", err)
	}

	lg := zerolog.Nop()
	if opts.Logger != nil {
		lg = opts.Logger.With().Str("component", "meshDirect").Logger()
	}

	scheme := "http"
	var tr *http.Transport
	if opts.TLSClientConfig != nil || opts.TLSServerConfig != nil {
		scheme = "https"
		var p http.Protocols
		p.SetHTTP1(true)
		p.SetHTTP2(true)
		tr = &http.Transport{
			TLSClientConfig:     opts.TLSClientConfig,
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
			Protocols:           &p,
		}
	} else {
		// Unencrypted HTTP/2 (h2c) multiplexed over persistent connections.
		// Standard h2c works natively both directly and through Linkerd/Envoy.
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		tr = &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
			Protocols:           &p,
		}
	}

	self := opts.Self.Clone()
	self.Ready = true
	if opts.Advertise != "" {
		self.Addr = opts.Advertise
	}
	if self.ID == "" {
		self.ID = self.Addr
	}

	return &DirectTransport{
		opts:     opts,
		logger:   lg,
		breaker:  transport.NewPeerBreaker(opts.CircuitBreakerThreshold, opts.CircuitBreakerCooldown),
		zenc:     zenc,
		zdec:     zdec,
		client:   &http.Client{Transport: tr},
		scheme:   scheme,
		self:     self,
		enriched: make(map[string]discovery.Peer),
		probing:  make(map[string]struct{}),
		pushWrks: make(map[string]*peerPushWorker),
		topics:   make(map[string][]transport.TopicHandler),
		stores:   make(map[string]storeEntry),
		dedupSet: make(map[string]struct{}, defaultDedupCap),
		dedupRing: make([]string, defaultDedupCap),
	}, nil
}

func (d *DirectTransport) Start(ctx context.Context) error {
	if !d.started.CompareAndSwap(false, true) {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.runCtx = runCtx
	d.runCancel = cancel

	ln, err := net.Listen("tcp", d.opts.Listen)
	if err != nil {
		cancel()
		return fmt.Errorf("mesh direct listen %s: %w", d.opts.Listen, err)
	}
	d.listener = ln

	// Resolve advertised address when Listen uses :0 or Advertise was omitted.
	d.selfMu.Lock()
	if d.self.Addr == "" {
		d.self.Addr = resolveAdvertiseAddr(ln.Addr().String())
	}
	if d.self.ID == "" {
		d.self.ID = d.self.Addr
	}
	d.selfMu.Unlock()

	mux := http.NewServeMux()
	mux.HandleFunc("/mesh/v1/info", d.withAuth(d.handleInfo))
	mux.HandleFunc("/mesh/v1/push", d.withAuth(d.handlePush))
	mux.HandleFunc("/mesh/v1/kv", d.withAuth(d.handleKV))

	var protos http.Protocols
	protos.SetHTTP1(true)
	if d.opts.TLSServerConfig != nil {
		protos.SetHTTP2(true)
	} else {
		protos.SetUnencryptedHTTP2(true)
	}

	d.server = &http.Server{
		Handler:           mux,
		TLSConfig:         d.opts.TLSServerConfig,
		Protocols:         &protos,
		ReadHeaderTimeout: 5 * time.Second,
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		var serveErr error
		if d.opts.TLSServerConfig != nil {
			serveErr = d.server.ServeTLS(ln, "", "")
		} else {
			serveErr = d.server.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			d.logger.Warn().Err(serveErr).Msg("mesh direct server stopped with error")
		}
	}()

	if d.opts.Discoverer != nil {
		if err := d.opts.Discoverer.Start(runCtx); err != nil {
			_ = d.Close()
			return fmt.Errorf("start peer discoverer: %w", err)
		}
		d.applyDiscoveredPeers(d.opts.Discoverer.Peers())
		ch, unsub := d.opts.Discoverer.Subscribe()
		d.unsubDisc = unsub
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			for {
				select {
				case <-runCtx.Done():
					return
				case snap, ok := <-ch:
					if !ok {
						return
					}
					d.applyDiscoveredPeers(snap)
				}
			}
		}()
	}

	return nil
}

func (d *DirectTransport) Close() error {
	if !d.closed.CompareAndSwap(false, true) {
		return nil
	}
	if d.runCancel != nil {
		d.runCancel()
	}
	if d.unsubDisc != nil {
		d.unsubDisc()
	}
	if d.opts.Discoverer != nil {
		_ = d.opts.Discoverer.Close()
	}

	// Stop all per-peer push workers.
	d.peersMu.Lock()
	workers := make([]*peerPushWorker, 0, len(d.pushWrks))
	for addr, w := range d.pushWrks {
		workers = append(workers, w)
		delete(d.pushWrks, addr)
	}
	d.peersMu.Unlock()
	for _, w := range workers {
		w.cancel()
	}
	for _, w := range workers {
		<-w.done
	}

	if d.server != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = d.server.Shutdown(sctx)
		cancel()
	}
	if tr, ok := d.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	d.wg.Wait()
	_ = d.zenc.Close()
	d.zdec.Close()
	return nil
}

func (d *DirectTransport) Self() discovery.Peer {
	d.selfMu.RLock()
	defer d.selfMu.RUnlock()
	return d.self.Clone()
}

// ListenAddr returns the actual bound TCP host:port after Start.
func (d *DirectTransport) ListenAddr() string {
	if d.listener == nil {
		return ""
	}
	return d.listener.Addr().String()
}

// Breaker returns the underlying per-peer circuit breaker for metrics/tests.
func (d *DirectTransport) Breaker() *transport.PeerBreaker {
	return d.breaker
}

func (d *DirectTransport) Peers(scope transport.Scope) []discovery.Peer {
	d.peersMu.RLock()
	cur := d.peers
	d.peersMu.RUnlock()
	return transport.FilterPeersByScope(d.Self(), cur, scope, false)
}

func (d *DirectTransport) RegisterTopic(topic string, handler transport.TopicHandler) {
	if topic == "" || handler == nil {
		return
	}
	d.handlersMu.Lock()
	d.topics[topic] = append(d.topics[topic], handler)
	d.handlersMu.Unlock()
}

func (d *DirectTransport) RegisterStore(namespace string, getter transport.StoreGetter, putter transport.StorePutter) {
	if namespace == "" {
		return
	}
	d.handlersMu.Lock()
	d.stores[namespace] = storeEntry{getter: getter, putter: putter}
	d.handlersMu.Unlock()
}

func (d *DirectTransport) Owner(scope transport.Scope, key string) (discovery.Peer, bool) {
	self := d.Self()
	d.peersMu.RLock()
	cur := d.peers
	d.peersMu.RUnlock()
	now := time.Now()
	candidates := transport.FilterPeersByScope(self, cur, scope, true)
	healthy := candidates[:0]
	for _, p := range candidates {
		if p.ID == self.ID || !d.breaker.IsOpen(p.ID, now) {
			healthy = append(healthy, p)
		}
	}
	if len(healthy) == 0 {
		return self, true
	}
	return transport.OwnerHRW(healthy, key)
}

var _ transport.LeaseRanker = (*DirectTransport)(nil)

func (d *DirectTransport) leaseEligiblePeers(scope transport.Scope) []discovery.Peer {
	self := d.Self()
	d.peersMu.RLock()
	cur := d.peers
	d.peersMu.RUnlock()
	now := time.Now()
	candidates := transport.FilterPeersByScope(self, cur, scope, true)
	eligible := candidates[:0]
	for _, p := range candidates {
		if p.FollowerOnly {
			continue
		}
		if p.ID == self.ID || !d.breaker.IsOpen(p.ID, now) {
			eligible = append(eligible, p)
		}
	}
	return eligible
}

// RankLeaseOwners returns eligible non-follower-only peers in scope ordered by
// Rendezvous Hash (HRW) priority for key (index 0 is the primary owner).
func (d *DirectTransport) RankLeaseOwners(scope transport.Scope, key string) []discovery.Peer {
	eligible := d.leaseEligiblePeers(scope)
	if len(eligible) == 0 {
		return nil
	}
	return transport.RankHRW(eligible, key)
}

func (d *DirectTransport) TryAcquireLease(_ context.Context, scope transport.Scope, key string, _ time.Duration) (bool, error) {
	self := d.Self()
	if self.FollowerOnly {
		return false, nil
	}
	eligible := d.leaseEligiblePeers(scope)
	if len(eligible) == 0 {
		return true, nil
	}
	owner, ok := transport.OwnerHRW(eligible, key)
	if !ok {
		return true, nil
	}
	return owner.ID == self.ID, nil
}

func (d *DirectTransport) Publish(_ context.Context, scope transport.Scope, topic, key string, payload []byte) error {
	if d.closed.Load() {
		return errors.New("mesh transport closed")
	}
	if len(payload) > d.opts.MaxPushBytes {
		return fmt.Errorf("mesh push payload %d exceeds limit %d", len(payload), d.opts.MaxPushBytes)
	}
	peers := d.Peers(scope)
	if len(peers) == 0 {
		return nil
	}
	self := d.Self()
	msg := transport.Message{
		ID:      randomMsgID(),
		Topic:   topic,
		Key:     key,
		Sender:  self.ID,
		Region:  self.Region,
		SentAt:  time.Now().UnixNano(),
		Payload: payload,
	}
	var targets []discovery.Peer
	if len(peers) <= d.opts.DirectFanoutLimit {
		targets = peers
	} else {
		msg.TTL = defaultGossipTTL
		targets = samplePeers(peers, d.opts.GossipFanout)
	}
	d.markSeen(msg.ID)

	wire, err := json.Marshal(&msg)
	if err != nil {
		return err
	}
	for _, p := range targets {
		d.enqueuePush(p, wire)
	}
	return nil
}

func (d *DirectTransport) Get(ctx context.Context, scope transport.Scope, namespace, key string, opts *transport.GetOptions) ([]byte, string, bool, error) {
	if d.closed.Load() {
		return nil, "", false, nil
	}
	self := d.Self()
	peers := d.Peers(scope)
	if len(peers) == 0 {
		return nil, "", false, nil
	}

	candidates := d.rankGetCandidates(self, scope, peers, namespace+"/"+key, opts)
	if len(candidates) == 0 {
		return nil, "", false, nil
	}

	// Try at most 2 peers (primary preferred/HRW owner + 1 fallback) under one
	// shared lookup deadline so total latency never exceeds the configured cap.
	maxTries := min(len(candidates), 2)
	overallBudget := d.opts.RequestTimeout
	if opts != nil && opts.Timeout > 0 {
		overallBudget = opts.Timeout
	} else if scope == transport.ScopeGlobal {
		for i := 0; i < maxTries; i++ {
			if transport.LocalityRank(self, candidates[i]) == 2 {
				overallBudget = d.opts.CrossRegionTimeout
				break
			}
		}
	}
	lookupCtx, lookupCancel := context.WithTimeout(ctx, overallBudget)
	defer lookupCancel()
	lookupDeadline, _ := lookupCtx.Deadline()

	for i := 0; i < maxTries; i++ {
		if lookupCtx.Err() != nil {
			break
		}
		now := time.Now()
		p := candidates[i]
		if !d.breaker.Allow(p.ID, now) {
			d.recordOp("store_get", "breaker_open", 0)
			continue
		}
		rctx := lookupCtx
		var attemptCancel context.CancelFunc
		if (opts == nil || opts.Timeout <= 0) && scope == transport.ScopeGlobal && transport.LocalityRank(self, p) < 2 {
			// Cap a regional attempt within a global lookup to RequestTimeout (or remaining overall budget).
			if rem := time.Until(lookupDeadline); rem > d.opts.RequestTimeout {
				rctx, attemptCancel = context.WithTimeout(lookupCtx, d.opts.RequestTimeout)
			}
		}
		start := time.Now()
		val, found, err := d.doGet(rctx, p, namespace, key)
		dur := time.Since(start)
		if attemptCancel != nil {
			attemptCancel()
		}
		if err != nil {
			d.recordOp("store_get", classifyTransportError(err), dur)
			callerTightBudget := opts != nil && opts.Timeout > 0 && opts.Timeout < d.opts.RequestTimeout
			// Never let a caller-canceled context or a caller-imposed deadline shorter
			// than RequestTimeout trip the shared peer circuit breaker or trigger
			// redundant peer reprobe handshakes.
			if ctx.Err() == nil && !(callerTightBudget && errors.Is(err, context.DeadlineExceeded)) {
				d.recordPeerFailure(p.ID, time.Now())
				d.revalidatePeer(p.Addr, false)
			}
			continue
		}
		d.recordOp("store_get", "ok", dur)
		d.recordPeerSuccess(p.ID)
		if found {
			return val, p.ID, true, nil
		}
	}
	return nil, "", false, nil
}

func (d *DirectTransport) Put(ctx context.Context, scope transport.Scope, namespace, key string, val []byte, ttl time.Duration) error {
	if d.closed.Load() {
		return nil
	}
	if len(val) > d.opts.MaxStoreBytes {
		return fmt.Errorf("mesh store payload %d exceeds limit %d", len(val), d.opts.MaxStoreBytes)
	}
	owner, ok := d.Owner(scope, namespace+"/"+key)
	if !ok || owner.ID == d.Self().ID {
		return nil
	}
	if !d.breaker.Allow(owner.ID, time.Now()) {
		d.recordOp("store_put", "breaker_open", 0)
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, d.opts.PushTimeout)
	defer cancel()
	start := time.Now()
	if err := d.doPut(rctx, owner, namespace, key, val, ttl); err != nil {
		d.recordOp("store_put", classifyTransportError(err), time.Since(start))
		if ctx.Err() == nil {
			d.recordPeerFailure(owner.ID, time.Now())
			d.revalidatePeer(owner.Addr, false)
		}
		return err
	}
	d.recordOp("store_put", "ok", time.Since(start))
	d.recordPeerSuccess(owner.ID)
	return nil
}

func (d *DirectTransport) rankGetCandidates(self discovery.Peer, scope transport.Scope, peers []discovery.Peer, hrwKey string, opts *transport.GetOptions) []discovery.Peer {
	out := make([]discovery.Peer, 0, len(peers))
	added := make(map[string]struct{}, len(peers))

	if opts != nil && opts.PreferredPeer != "" {
		for _, p := range peers {
			if p.ID == opts.PreferredPeer || p.Addr == opts.PreferredPeer {
				out = append(out, p)
				added[p.ID] = struct{}{}
				break
			}
		}
	}

	if scope == transport.ScopeGlobal {
		var localReg, remoteReg, allUnadded []discovery.Peer
		for _, p := range peers {
			if _, ok := added[p.ID]; ok {
				continue
			}
			allUnadded = append(allUnadded, p)
			if transport.LocalityRank(self, p) < 2 {
				localReg = append(localReg, p)
			} else {
				remoteReg = append(remoteReg, p)
			}
		}
		rankedLocal := transport.RankHRW(localReg, hrwKey)
		rankedRemote := transport.RankHRW(remoteReg, hrwKey)
		// Put writes to the global HRW owner across all peers. When a global
		// lookup has no PreferredPeer and >= 1 local peer, try 1 fast regional
		// peer first and reserve the 2nd attempt for the global HRW write owner
		// whenever that owner lives in a remote region.
		if len(out) == 0 && len(rankedLocal) >= 1 && len(rankedRemote) >= 1 {
			if globalOwner, ok := transport.OwnerHRW(allUnadded, hrwKey); ok && transport.LocalityRank(self, globalOwner) == 2 {
				out = append(out, rankedLocal[0], globalOwner)
				out = append(out, rankedLocal[1:]...)
				for _, p := range rankedRemote {
					if p.ID != globalOwner.ID {
						out = append(out, p)
					}
				}
				return out
			}
		}
		out = append(out, rankedLocal...)
		out = append(out, rankedRemote...)
		return out
	}

	var rest []discovery.Peer
	for _, p := range peers {
		if _, ok := added[p.ID]; !ok {
			rest = append(rest, p)
		}
	}
	return append(out, transport.RankHRW(rest, hrwKey)...)
}

func (d *DirectTransport) doGet(ctx context.Context, peer discovery.Peer, namespace, key string) ([]byte, bool, error) {
	u := fmt.Sprintf("%s://%s/mesh/v1/kv?ns=%s&k=%s", d.scheme, peer.Addr, url.QueryEscape(namespace), url.QueryEscape(key))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept-Encoding", "zstd")
	if d.opts.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.AuthToken)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	d.checkPeerResponseHeaders(peer, resp)

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, false, fmt.Errorf("peer %s kv status %d", peer.ID, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(d.opts.MaxStoreBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > d.opts.MaxStoreBytes {
		return nil, false, errors.New("peer kv payload exceeds maxStoreBytes")
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "zstd") {
		decoded, err := transport.DecodeZstdBounded(body, int64(d.opts.MaxStoreBytes))
		if err != nil {
			return nil, false, fmt.Errorf("zstd decode: %w", err)
		}
		return decoded, true, nil
	}
	return body, true, nil
}

func (d *DirectTransport) doPut(ctx context.Context, peer discovery.Peer, namespace, key string, val []byte, ttl time.Duration) error {
	u := fmt.Sprintf("%s://%s/mesh/v1/kv?ns=%s&k=%s&ttlMs=%d", d.scheme, peer.Addr, url.QueryEscape(namespace), url.QueryEscape(key), ttl.Milliseconds())
	body := val
	compressed := false
	if len(val) >= zstdCompressThreshold {
		body = d.zenc.EncodeAll(val, nil)
		compressed = true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if compressed {
		req.Header.Set("Content-Encoding", "zstd")
	}
	if d.opts.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.AuthToken)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	d.checkPeerResponseHeaders(peer, resp)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("peer %s kv put status %d", peer.ID, resp.StatusCode)
	}
	return nil
}

func (d *DirectTransport) recordOp(op, outcome string, dur time.Duration) {
	if d.opts.OnTransportOp != nil {
		d.opts.OnTransportOp(op, outcome, dur)
	}
}

func (d *DirectTransport) recordPeerEvent(event string) {
	if d.opts.OnPeerEvent != nil {
		d.opts.OnPeerEvent(event)
	}
}

func (d *DirectTransport) recordPeerFailure(peerID string, now time.Time) {
	if d.breaker.RecordFailure(peerID, now) {
		d.recordPeerEvent("breaker_open")
	}
}

func (d *DirectTransport) recordPeerSuccess(peerID string) {
	if d.breaker.RecordSuccess(peerID) {
		d.recordPeerEvent("breaker_closed")
	}
}

func classifyTransportError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "error"
}

func (d *DirectTransport) enqueuePush(peer discovery.Peer, wire []byte) {
	// Non-consuming check here so only runPushWorker claims the single half-open
	// probe slot once cooldown expires.
	if d.breaker.IsOpen(peer.ID, time.Now()) {
		d.recordOp("push", "breaker_open", 0)
		return
	}
	d.peersMu.Lock()
	if d.closed.Load() {
		d.peersMu.Unlock()
		return
	}
	w, ok := d.pushWrks[peer.Addr]
	if !ok {
		wctx, wcancel := context.WithCancel(d.runCtx)
		w = &peerPushWorker{
			peer:   peer,
			ch:     make(chan []byte, defaultPushQueueSize),
			cancel: wcancel,
			done:   make(chan struct{}),
		}
		d.pushWrks[peer.Addr] = w
		go d.runPushWorker(wctx, w)
	}
	d.peersMu.Unlock()

	select {
	case w.ch <- wire:
	default:
		// Non-blocking drop when peer push queue is saturated.
		d.recordOp("push", "dropped_queue_full", 0)
	}
}

func (d *DirectTransport) runPushWorker(ctx context.Context, w *peerPushWorker) {
	defer close(w.done)
	targetURL := fmt.Sprintf("%s://%s/mesh/v1/push", d.scheme, w.peer.Addr)
	for {
		select {
		case <-ctx.Done():
			return
		case wire := <-w.ch:
			if !d.breaker.Allow(w.peer.ID, time.Now()) {
				d.recordOp("push", "breaker_open", 0)
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, d.opts.PushTimeout)
			body := wire
			compressed := false
			if len(wire) >= zstdCompressThreshold {
				body = d.zenc.EncodeAll(wire, nil)
				compressed = true
			}
			req, err := http.NewRequestWithContext(pctx, http.MethodPost, targetURL, bytes.NewReader(body))
			if err != nil {
				cancel()
				d.recordOp("push", "error", 0)
				d.recordPeerFailure(w.peer.ID, time.Now())
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			if compressed {
				req.Header.Set("Content-Encoding", "zstd")
			}
			if d.opts.AuthToken != "" {
				req.Header.Set("Authorization", "Bearer "+d.opts.AuthToken)
			}
			start := time.Now()
			resp, err := d.client.Do(req)
			dur := time.Since(start)
			cancel()
			if err != nil {
				d.recordOp("push", classifyTransportError(err), dur)
				d.recordPeerFailure(w.peer.ID, time.Now())
				d.revalidatePeer(w.peer.Addr, false)
				continue
			}
			d.checkPeerResponseHeaders(w.peer, resp)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				d.recordOp("push", "ok", dur)
				d.recordPeerSuccess(w.peer.ID)
			} else {
				d.recordOp("push", "error", dur)
				d.recordPeerFailure(w.peer.ID, time.Now())
			}
		}
	}
}

// HTTP handlers

func (d *DirectTransport) withAuth(next http.HandlerFunc) http.HandlerFunc {
	if d.opts.AuthToken == "" {
		return next
	}
	want := []byte("Bearer " + d.opts.AuthToken)
	return func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (d *DirectTransport) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d.Self())
}

func (d *DirectTransport) writeSelfHeaders(w http.ResponseWriter) {
	self := d.Self()
	if self.ID != "" {
		w.Header().Set("X-Mesh-Peer-Id", self.ID)
	}
	w.Header().Set("X-Mesh-Follower-Only", strconv.FormatBool(self.FollowerOnly))
}

func (d *DirectTransport) checkPeerResponseHeaders(peer discovery.Peer, resp *http.Response) {
	if resp == nil {
		return
	}
	gotID := resp.Header.Get("X-Mesh-Peer-Id")
	gotFollowerStr := resp.Header.Get("X-Mesh-Follower-Only")
	mismatch := gotID != "" && gotID != peer.ID
	if !mismatch && gotFollowerStr != "" {
		if gotFollower, err := strconv.ParseBool(gotFollowerStr); err == nil && gotFollower != peer.FollowerOnly {
			mismatch = true
		}
	}
	if mismatch {
		d.revalidatePeer(peer.Addr, true)
	}
}

func (d *DirectTransport) revalidatePeer(addr string, invalidateNow bool) {
	if addr == "" || d.closed.Load() {
		return
	}
	d.peersMu.Lock()
	if !d.hasRawPeerLocked(addr) {
		d.peersMu.Unlock()
		return
	}
	var target discovery.Peer
	for _, rp := range d.rawPeers {
		if rp.Addr == addr {
			target = rp
			break
		}
	}
	var staleWorker *peerPushWorker
	changed := false
	if invalidateNow {
		delete(d.enriched, addr)
		if w, ok := d.pushWrks[addr]; ok {
			staleWorker = w
			delete(d.pushWrks, addr)
		}
		nextPeers := d.rebuildPeersLocked(d.Self())
		changed = !discovery.PeersEqual(d.peers, nextPeers)
		d.peers = nextPeers
	}
	alreadyProbing := false
	if _, inFlight := d.probing[addr]; inFlight {
		alreadyProbing = true
	} else {
		d.probing[addr] = struct{}{}
	}
	d.peersMu.Unlock()

	if staleWorker != nil {
		staleWorker.cancel()
	}
	if changed {
		d.notifyPeersChanged()
	}
	if alreadyProbing {
		return
	}
	d.recordPeerEvent("reprobed")
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.probePeerInfo(target)
	}()
}

func (d *DirectTransport) rebuildPeersLocked(self discovery.Peer) []discovery.Peer {
	merged := make([]discovery.Peer, 0, len(d.rawPeers))
	for _, rp := range d.rawPeers {
		if rp.Addr == "" || rp.Addr == self.Addr {
			continue
		}
		enr, ok := d.enriched[rp.Addr]
		if !ok {
			continue
		}
		rp.ID = enr.ID
		if enr.Region != "" {
			rp.Region = enr.Region
		}
		if enr.Zone != "" {
			rp.Zone = enr.Zone
		}
		rp.FollowerOnly = enr.FollowerOnly
		if self.ID != "" && rp.ID == self.ID {
			continue
		}
		merged = append(merged, rp)
	}
	return discovery.NormalizePeers(merged)
}

func (d *DirectTransport) handlePush(w http.ResponseWriter, r *http.Request) {
	d.writeSelfHeaders(w)
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	maxEnvelope := int64(d.opts.MaxPushBytes)*2 + 1024
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEnvelope+1))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > maxEnvelope {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
		decoded, derr := transport.DecodeZstdBounded(body, maxEnvelope)
		if derr != nil {
			if errors.Is(derr, transport.ErrDecodedPayloadTooLarge) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid zstd push body", http.StatusBadRequest)
			return
		}
		body = decoded
	}
	var msg transport.Message
	if err := json.Unmarshal(body, &msg); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if msg.Topic == "" || len(msg.Payload) > d.opts.MaxPushBytes {
		http.Error(w, "invalid message", http.StatusBadRequest)
		return
	}
	if msg.Sender == d.Self().ID {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if msg.ID != "" && !d.markSeen(msg.ID) {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	d.handlersMu.RLock()
	handlers := append([]transport.TopicHandler(nil), d.topics[msg.Topic]...)
	d.handlersMu.RUnlock()

	for _, h := range handlers {
		h(d.runCtx, msg)
	}

	// Multi-hop gossip forwarding when pool exceeded directFanoutLimit.
	if msg.TTL > 1 {
		fwd := msg
		fwd.TTL--
		if wire, err := json.Marshal(&fwd); err == nil {
			scope := transport.ScopeRegion
			if fwd.Region != "" && d.Self().Region != "" && fwd.Region != d.Self().Region {
				scope = transport.ScopeGlobal
			}
			peers := d.Peers(scope)
			for _, p := range samplePeers(peers, d.opts.GossipFanout) {
				if p.ID != msg.Sender {
					d.enqueuePush(p, wire)
				}
			}
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (d *DirectTransport) handleKV(w http.ResponseWriter, r *http.Request) {
	d.writeSelfHeaders(w)
	ns := r.URL.Query().Get("ns")
	key := r.URL.Query().Get("k")
	if ns == "" || key == "" {
		http.Error(w, "missing ns or k", http.StatusBadRequest)
		return
	}
	d.handlersMu.RLock()
	entry, ok := d.stores[ns]
	d.handlersMu.RUnlock()
	if !ok {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet:
		if entry.getter == nil {
			http.NotFound(w, r)
			return
		}
		val, found, err := entry.getter(r.Context(), key)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		if len(val) > d.opts.MaxStoreBytes {
			http.Error(w, "value too large", http.StatusInternalServerError)
			return
		}
		if len(val) >= zstdCompressThreshold && strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
			comp := d.zenc.EncodeAll(val, nil)
			w.Header().Set("Content-Encoding", "zstd")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(comp)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(val)

	case http.MethodPut:
		if entry.putter == nil {
			http.Error(w, "put unsupported", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, int64(d.opts.MaxStoreBytes)+1))
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if len(body) > d.opts.MaxStoreBytes {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
			decoded, err := transport.DecodeZstdBounded(body, int64(d.opts.MaxStoreBytes))
			if err != nil {
				if errors.Is(err, transport.ErrDecodedPayloadTooLarge) {
					http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "invalid zstd", http.StatusBadRequest)
				return
			}
			body = decoded
		}
		var ttl time.Duration
		if msStr := r.URL.Query().Get("ttlMs"); msStr != "" {
			if ms, err := strconv.ParseInt(msStr, 10, 64); err == nil && ms > 0 {
				ttl = time.Duration(ms) * time.Millisecond
			}
		}
		if err := entry.putter(r.Context(), key, body, ttl); err != nil {
			http.Error(w, "put failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// Peer snapshot merge & handshake enrichment

// SetOnPeersChanged registers a callback invoked whenever the admitted peer
// membership changes (e.g. after /mesh/v1/info admission or peer departure).
func (d *DirectTransport) SetOnPeersChanged(fn func()) {
	d.peersMu.Lock()
	d.onPeersChanged = fn
	d.peersMu.Unlock()
}

func (d *DirectTransport) notifyPeersChanged() {
	d.peersMu.RLock()
	fn := d.onPeersChanged
	d.peersMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (d *DirectTransport) applyDiscoveredPeers(raw []discovery.Peer) {
	self := d.Self()
	var probeAddrs []discovery.Peer

	d.peersMu.Lock()
	d.rawPeers = append([]discovery.Peer(nil), raw...)
	activeAddrs := make(map[string]struct{}, len(raw))
	merged := make([]discovery.Peer, 0, len(raw))
	for _, p := range raw {
		if p.Addr == "" {
			continue
		}
		activeAddrs[p.Addr] = struct{}{}
		if p.Addr == self.Addr {
			continue
		}
		if enr, ok := d.enriched[p.Addr]; ok {
			p.ID = enr.ID
			if enr.Region != "" {
				p.Region = enr.Region
			}
			if enr.Zone != "" {
				p.Zone = enr.Zone
			}
			p.FollowerOnly = enr.FollowerOnly
			if self.ID != "" && p.ID == self.ID {
				continue
			}
			merged = append(merged, p)
		} else if _, inFlight := d.probing[p.Addr]; !inFlight {
			// Resolve each peer's advertised instanceId, region, zone, and
			// followerOnly flag via /mesh/v1/info before admitting it into
			// elections so all pods hash identical candidate identities even
			// when Kubernetes pod names differ from mesh.instanceId.
			d.probing[p.Addr] = struct{}{}
			probeAddrs = append(probeAddrs, p)
		}
	}
	nextPeers := discovery.NormalizePeers(merged)
	changed := !discovery.PeersEqual(d.peers, nextPeers)
	d.peers = nextPeers

	// Clean up push workers and enriched metadata for departed peers.
	var stale []*peerPushWorker
	for addr, w := range d.pushWrks {
		if _, ok := activeAddrs[addr]; !ok {
			stale = append(stale, w)
			delete(d.pushWrks, addr)
		}
	}
	removedCount := 0
	for addr := range d.enriched {
		if _, ok := activeAddrs[addr]; !ok {
			delete(d.enriched, addr)
			removedCount++
		}
	}
	d.peersMu.Unlock()

	for range removedCount {
		d.recordPeerEvent("removed")
	}

	for _, w := range stale {
		w.cancel()
	}
	if changed {
		d.notifyPeersChanged()
	}

	// Best-effort handshake probe (with bounded backoff retry for staggered
	// startups where peers come online after initial discovery).
	for _, p := range probeAddrs {
		if p.Addr == self.Addr {
			continue
		}
		p := p
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.probePeerInfo(p)
		}()
	}
}

func (d *DirectTransport) isRawPeer(addr string) bool {
	d.peersMu.RLock()
	defer d.peersMu.RUnlock()
	for _, rp := range d.rawPeers {
		if rp.Addr == addr {
			return true
		}
	}
	return false
}

func (d *DirectTransport) probePeerInfo(p discovery.Peer) {
	defer func() {
		d.peersMu.Lock()
		delete(d.probing, p.Addr)
		d.peersMu.Unlock()
	}()

	backoff := 50 * time.Millisecond
	const maxBackoff = 5 * time.Second

	for {
		if d.closed.Load() || d.runCtx.Err() != nil || !d.isRawPeer(p.Addr) {
			return
		}
		if info, ok := d.fetchPeerInfoOnce(p.Addr); ok {
			info.Addr = p.Addr
			info.Ready = true

			self := d.Self()
			d.peersMu.Lock()
			if !d.hasRawPeerLocked(p.Addr) {
				d.peersMu.Unlock()
				return
			}
			_, wasEnriched := d.enriched[p.Addr]
			d.enriched[p.Addr] = info
			var replacedWorker *peerPushWorker
			if w, ok := d.pushWrks[p.Addr]; ok && (w.peer.ID != info.ID || w.peer.FollowerOnly != info.FollowerOnly) {
				replacedWorker = w
				delete(d.pushWrks, p.Addr)
			}
			nextPeers := d.rebuildPeersLocked(self)
			changed := !discovery.PeersEqual(d.peers, nextPeers)
			d.peers = nextPeers
			d.peersMu.Unlock()

			if !wasEnriched && (self.ID == "" || info.ID != self.ID) {
				d.recordPeerEvent("admitted")
			}

			if replacedWorker != nil {
				replacedWorker.cancel()
			}
			if changed {
				d.notifyPeersChanged()
			}
			return
		}

		timer := time.NewTimer(backoff)
		select {
		case <-d.runCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func (d *DirectTransport) hasRawPeerLocked(addr string) bool {
	for _, rp := range d.rawPeers {
		if rp.Addr == addr {
			return true
		}
	}
	return false
}

func (d *DirectTransport) fetchPeerInfoOnce(addr string) (discovery.Peer, bool) {
	pctx, cancel := context.WithTimeout(d.runCtx, 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, fmt.Sprintf("%s://%s/mesh/v1/info", d.scheme, addr), nil)
	if err != nil {
		d.recordOp("handshake", "error", 0)
		return discovery.Peer{}, false
	}
	if d.opts.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+d.opts.AuthToken)
	}
	start := time.Now()
	resp, err := d.client.Do(req)
	dur := time.Since(start)
	if err != nil {
		d.recordOp("handshake", classifyTransportError(err), dur)
		return discovery.Peer{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		d.recordOp("handshake", "error", dur)
		return discovery.Peer{}, false
	}
	var info discovery.Peer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&info); err != nil || info.ID == "" {
		d.recordOp("handshake", "error", dur)
		return discovery.Peer{}, false
	}
	d.recordOp("handshake", "ok", dur)
	return info, true
}

func (d *DirectTransport) markSeen(id string) bool {
	d.dedupMu.Lock()
	defer d.dedupMu.Unlock()
	if _, exists := d.dedupSet[id]; exists {
		return false
	}
	if old := d.dedupRing[d.dedupPos]; old != "" {
		delete(d.dedupSet, old)
	}
	d.dedupRing[d.dedupPos] = id
	d.dedupPos = (d.dedupPos + 1) % len(d.dedupRing)
	d.dedupSet[id] = struct{}{}
	return true
}

func randomMsgID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func samplePeers(peers []discovery.Peer, k int) []discovery.Peer {
	if len(peers) <= k {
		return peers
	}
	// #nosec G404 -- non-cryptographic peer gossip fanout sampling
	perm := mathrand.Perm(len(peers))
	out := make([]discovery.Peer, k)
	for i := 0; i < k; i++ {
		out[i] = peers[perm[i]]
	}
	return out
}

func resolveAdvertiseAddr(bound string) string {
	host, port, err := net.SplitHostPort(bound)
	if err != nil {
		return bound
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		return bound
	}
	ifaces, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range ifaces {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
				return net.JoinHostPort(ipnet.IP.String(), port)
			}
		}
	}
	return net.JoinHostPort("127.0.0.1", port)
}
