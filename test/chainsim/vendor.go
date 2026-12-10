package chainsim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/gorilla/websocket"
)

// Faults are a vendor's app-level faults; the zero value is a healthy node.
type Faults struct {
	Down            bool          // HTTP 503, ws upgrades refused, open sockets closed
	Held            bool          // block and head answers wait until it clears; newHeads pushes nothing meanwhile, then its head
	Lag             uint64        // serves the canonical block this far below the head
	HeadDelay       time.Duration // serves a canonical block only this long after it was minted
	HeadJitter      time.Duration // serves each canonical block a further [0, HeadJitter] after HeadDelay, fixed per vendor and block
	TagDelay        time.Duration // eth_blockNumber and the latest tag name its newest block served at least this long, as a load balancer whose head readers trail its block readers; newHeads pushes do not wait
	BlockLag        time.Duration // eth_getBlockByNumber of a number and eth_getBlockByHash serve a block only this long after its tag names it, as a load balancer whose head readers lead its block readers; receipts, logs and state do not wait
	LogsLag         time.Duration // eth_getLogs, by range or blockHash, leaves out a block's logs until this long after its tag names it, as a vendor whose log index trails its head: its [] for the block reads as a block with no logs; receipts and blocks do not wait
	PushDelay       time.Duration // newHeads pushes leave this long after the vendor serves the block over HTTP
	Frozen          bool          // head stops moving; still answers what it holds
	WrongChainID    bool          // eth_chainId answers another chain
	ChainIDHeld     bool          // eth_chainId answers wait until it clears
	NullHeld        bool          // null for blocks by number or hash, even below its head
	WrongHashes     bool          // newHeads pushes carry a hash the header does not hash to
	BareHeaders     bool          // blocks and newHeads pushes lack stateRoot (Bare): no header format encodes them
	NullReceipts    bool          // eth_getBlockReceipts answers null
	ReceiptsDown    bool          // eth_getBlockReceipts answers -32603
	TxReceiptsDown  bool          // eth_getTransactionReceipt and eth_getTransactionByHash fail with HTTP 503
	ReceiptsLead    time.Duration // eth_getTransactionReceipt answers a canonical block's receipts this long before the vendor serves the block, as a flashblocks node answers preconfirmed receipts; blocks, head and pushes do not move
	LogsDown        bool          // eth_getLogs answers -32603
	CapLogs         bool          // eth_getLogs one log short where the bloom and logIndexes hide it (lastLogCovered)
	TruncReceipts   bool          // receipts without their last 10
	ForgedLog       bool          // receipts whose first log's data is forged
	WrongBloom      bool          // receipts whose logsBloom is zero
	ParentHash      bool          // receipts that name the parent's hash as their blockHash
	OffBloom        bool          // receipts whose logsBloom is set but not the header's (bloomMatch)
	NoReceipts      bool          // eth_getBlockReceipts answers -32601
	Throttled       bool          // HTTP 429; -32005 over ws
	Capacity        bool          // -32005 compute units exceeded, on every method
	NoNewHeads      bool          // eth_subscribe newHeads answers unsupported
	RefuseLatest    bool          // eth_getBlockByNumber(latest) answers unsupported
	NoFinalized     bool          // the finalized and safe tags answer invalid, as on a chain with none
	RefuseFinalized bool          // the finalized and safe tags answer unsupported, as Prism's readers do
	Slow            time.Duration // every answer waits this long
	SlowReceipts    time.Duration // receipts and logs answers wait this long more
	SlowTxReceipts  time.Duration // eth_getTransactionReceipt and eth_getTransactionByHash answers wait this long more
	SlowHistory     time.Duration // answers by hash, and by number below its head, wait this long more
	SilentHeads     bool          // newHeads subscriptions stay open and push nothing
	SilentPending   bool          // newPendingTransactions subscriptions push nothing
	Ahead           uint64        // eth_blockNumber and the latest tag claim a head this far above its own
	Syncing         bool          // eth_syncing answers in progress; still serves what it holds
	FinalityDepth   uint64        // finalized tag this far below its head; 0 is FinalizedLag
	StaleState      uint64        // eth_call at latest (or no block) executes this far below its head; numbered calls are right
	Forbidden       bool          // HTTP 403 with an HTML body on every call and ws upgrade, as a CDN ban or a revoked key
	// Pruned: history more than this far below its head is gone, as on a
	// tip-only plan: blocks by number or hash, receipts, logs and calls
	// there answer null ([] for eth_getLogs).
	Pruned uint64
	// PrunedForbidden: an HTTP request that asks for pruned history gets
	// HTTP 403 with an HTML body instead, as a plan behind Cloudflare
	// answers; over ws it still answers null.
	PrunedForbidden bool
}

// Stats are what a vendor counted since it started.
type Stats struct {
	Calls                                                                   int64 // JSON-RPC calls answered, over HTTP and ws, batch members each
	Connects, HeadsSubscribes, PendingSubscribes, LogsSubscribes, Throttled int64
	HeadsRefused                                                            int64 // newHeads subscribes NoNewHeads refused
	ReceiptsCalls, LogsCalls                                                int64 // eth_getBlockReceipts, eth_getLogs calls
	SlowAnswers                                                             int64 // answers a Slow fault delayed
	ForgedHeads                                                             int64 // heads pushed with a wrong hash, once per head
	CappedLogs                                                              int64 // eth_getLogs answers CapLogs cut short
	CapacityRefused                                                         int64 // calls a Capacity fault refused
	ForbiddenLatest                                                         int64 // eth_getBlockByNumber(latest) calls a Forbidden fault refused
	PrunedRefused                                                           int64 // calls or HTTP requests a Pruned fault answered null or 403
}

// Vendor is one simulated node of a chain, on its own listener.
type Vendor struct {
	ID   string
	Name string // upstreams of one vendor share it
	WS   bool

	chain *Chain
	ln    net.Listener
	srv   *http.Server

	// Guarded by chain.mu.
	tip    *Block
	seen   map[Hash]bool
	faults Faults
	fork   *Fork
	conns  map[*wsConn]bool
	// held closes when ChainIDHeld clears, blocksHeld when Held clears;
	// each nil while its fault is off.
	held, blocksHeld chan struct{}
	// heldTip is the tip when Held was set: a release pushes a tip that
	// moved since.
	heldTip *Block
	// numberCalls are the eth_getBlockByNumber calls for each explicit
	// number.
	numberCalls map[uint64][]numberCall
	// receipts counts eth_getBlockReceipts calls per block; served are the
	// blocks answered with their receipts in full.
	receipts map[Hash]int
	served   map[Hash]bool
	// latestCalls are the eth_getBlockByNumber(latest) calls answered.
	latestCalls []LatestCall
	// methodCalls counts the JSON-RPC calls answered, per method.
	methodCalls map[string]int64

	connects, headsSubs, pendingSubs, logsSubs, throttled, receiptsCalls  atomic.Int64
	logsCalls, slowAnswers, forgedHeads, cappedLogs, subSeq, headsRefused atomic.Int64
	capacityRefused, forbiddenLatest, prunedRefused, calls                atomic.Int64
}

// LatestCall is one eth_getBlockByNumber(latest) call a vendor answered.
type LatestCall struct {
	At      time.Time
	Refused bool // RefuseLatest refused it
}

type wsConn struct {
	c  *websocket.Conn
	mu sync.Mutex
	// pushes queues subscription notifications for the connection's own
	// writer, so a peer that stops reading never stalls the chain's tick
	// for every other connection; done ends the writer.
	pushes chan interface{}
	done   chan struct{}
	// Guarded by chain.mu.
	heads   map[string]bool
	pending map[string]bool
}

// wsPushQueue is how many notifications a connection may owe its peer;
// past it the vendor drops the peer, as a node drops a subscriber that
// does not read.
const wsPushQueue = 1024

func (w *wsConn) write(v interface{}) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return w.c.WriteJSON(v)
}

func (w *wsConn) writePushes() {
	for {
		select {
		case <-w.done:
			return
		case m := <-w.pushes:
			if w.write(m) != nil {
				_ = w.c.Close()
				return
			}
		}
	}
}

type push struct {
	conn *wsConn
	sub  string
	res  interface{}
}

func notification(sub string, res interface{}) map[string]interface{} {
	return map[string]interface{}{
		"jsonrpc": "2.0", "method": "eth_subscription",
		"params": map[string]interface{}{"subscription": sub, "result": res},
	}
}

func writePushes(ps []push) {
	for _, p := range ps {
		select {
		case p.conn.pushes <- notification(p.sub, p.res):
		default:
			_ = p.conn.c.Close()
		}
	}
}

// AddVendor starts a vendor on a free 127.0.0.1 port. A ws vendor answers
// JSON-RPC over WebSocket; every vendor answers HTTP POST too.
func (c *Chain) AddVendor(id, name string, ws bool) (*Vendor, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	v := &Vendor{ID: id, Name: name, WS: ws, chain: c, ln: ln, seen: make(map[Hash]bool), conns: make(map[*wsConn]bool),
		numberCalls: make(map[uint64][]numberCall), receipts: make(map[Hash]int), served: make(map[Hash]bool), methodCalls: make(map[string]int64)}
	v.srv = &http.Server{Handler: v, ReadHeaderTimeout: 10 * time.Second}
	c.mu.Lock()
	v.setTipLocked(c.tipLocked())
	c.vendors = append(c.vendors, v)
	c.mu.Unlock()
	go func() { _ = v.srv.Serve(ln) }()
	return v, nil
}

// Addr is the vendor's host:port.
func (v *Vendor) Addr() string { return v.ln.Addr().String() }

// URL is the endpoint an upstream config names.
func (v *Vendor) URL() string {
	if v.WS {
		return "ws://" + v.Addr()
	}
	return "http://" + v.Addr()
}

// Faults are the vendor's current faults.
func (v *Vendor) Faults() Faults {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	return v.faults
}

// SetFaults replaces the vendor's faults; its view follows at once.
func (v *Vendor) SetFaults(f Faults) { v.Update(func(old *Faults) { *old = f }) }

// Update changes some of the vendor's faults in one step; its view follows
// at once.
func (v *Vendor) Update(fn func(*Faults)) {
	c := v.chain
	c.mu.Lock()
	fn(&v.faults)
	f := v.faults
	switch {
	case f.ChainIDHeld && v.held == nil:
		v.held = make(chan struct{})
	case !f.ChainIDHeld && v.held != nil:
		close(v.held)
		v.held = nil
	}
	var pushes []push
	switch {
	case f.Held && v.blocksHeld == nil:
		v.blocksHeld, v.heldTip = make(chan struct{}), v.tip
	case !f.Held && v.blocksHeld != nil:
		close(v.blocksHeld)
		v.blocksHeld = nil
		if v.tip != v.heldTip {
			pushes = v.headPushesLocked(pushes)
		}
	}
	var drop []*wsConn
	if f.Down {
		for w := range v.conns {
			drop = append(drop, w)
		}
	}
	c.mu.Unlock()
	for _, w := range drop {
		_ = w.c.Close()
	}
	writePushes(pushes)
	c.refresh()
}

// Head is the block the vendor serves as latest.
func (v *Vendor) Head() *Block {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	return v.tip
}

// ServesAt is when the vendor first answers method for b: its mint, plus
// HeadDelay and its HeadJitter share, plus BlockLag for a block read by
// number or hash, or LogsLag for its logs.
func (v *Vendor) ServesAt(b *Block, method string) time.Time {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	at := b.MintedAt.Add(v.serveDelayLocked(b))
	switch method {
	case "eth_getBlockByNumber", "eth_getBlockByHash":
		at = at.Add(v.faults.BlockLag)
	case "eth_getLogs":
		at = at.Add(v.faults.LogsLag)
	}
	return at
}

// LatestCalls are the eth_getBlockByNumber(latest) calls the vendor
// answered in [from, to], oldest first.
func (v *Vendor) LatestCalls(from, to time.Time) []LatestCall {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	var out []LatestCall
	for _, c := range v.latestCalls {
		if !c.At.Before(from) && !c.At.After(to) {
			out = append(out, c)
		}
	}
	return out
}

// numberCall is one eth_getBlockByNumber call for an explicit number: when,
// and whether it asked for full transactions.
type numberCall struct {
	at   time.Time
	full bool
}

// NumberCalls counts the eth_getBlockByNumber calls for explicit number n
// with full transactions as full that the vendor answered in [from, to].
// The flag tells a client's own requests apart from other readers of n.
func (v *Vendor) NumberCalls(n uint64, full bool, from, to time.Time) int {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	k := 0
	for _, c := range v.numberCalls[n] {
		if c.full == full && !c.at.Before(from) && !c.at.After(to) {
			k++
		}
	}
	return k
}

// MethodCalls counts the method calls the vendor answered, over HTTP and
// ws, batch members each.
func (v *Vendor) MethodCalls(method string) int64 {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	return v.methodCalls[method]
}

// Stats are the vendor's counters.
func (v *Vendor) Stats() Stats {
	return Stats{Calls: v.calls.Load(), Connects: v.connects.Load(), HeadsSubscribes: v.headsSubs.Load(), PendingSubscribes: v.pendingSubs.Load(),
		LogsSubscribes: v.logsSubs.Load(), Throttled: v.throttled.Load(), HeadsRefused: v.headsRefused.Load(), ReceiptsCalls: v.receiptsCalls.Load(),
		LogsCalls: v.logsCalls.Load(), SlowAnswers: v.slowAnswers.Load(), ForgedHeads: v.forgedHeads.Load(), CappedLogs: v.cappedLogs.Load(),
		CapacityRefused: v.capacityRefused.Load(), ForbiddenLatest: v.forbiddenLatest.Load(), PrunedRefused: v.prunedRefused.Load()}
}

// ReceiptsOf are the eth_getBlockReceipts calls the vendor got for block h,
// and whether it answered one with the block's receipts in full.
func (v *Vendor) ReceiptsOf(h Hash) (calls int, served bool) {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	return v.receipts[h], v.served[h]
}

// OpenHeads counts the newHeads subscriptions open on the vendor's
// sockets now: subscribed and not unsubscribed, on a socket still open.
func (v *Vendor) OpenHeads() int {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	n := 0
	for w := range v.conns {
		n += len(w.heads)
	}
	return n
}

// Push writes raws, in order, on each of the vendor's newHeads
// subscriptions at once, past its push queue, as a node that floods its
// subscribers. It returns how many messages it wrote.
func (v *Vendor) Push(raws ...json.RawMessage) int {
	type sub struct {
		w  *wsConn
		id string
	}
	var subs []sub
	v.chain.mu.Lock()
	for w := range v.conns {
		for id := range w.heads {
			subs = append(subs, sub{w, id})
		}
	}
	v.chain.mu.Unlock()
	n := 0
	for _, s := range subs {
		for _, raw := range raws {
			if s.w.write(notification(s.id, raw)) != nil {
				break
			}
			n++
		}
	}
	return n
}

func (v *Vendor) close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = v.srv.Shutdown(ctx)
	_ = v.srv.Close()
	v.chain.mu.Lock()
	var conns []*wsConn
	for w := range v.conns {
		conns = append(conns, w)
	}
	v.chain.mu.Unlock()
	for _, w := range conns {
		_ = w.c.Close()
	}
}

func (v *Vendor) targetLocked() *Block {
	switch {
	case v.faults.Frozen:
		return v.tip
	case v.fork != nil:
		return v.fork.tip
	}
	tip := v.chain.tipLocked()
	if v.faults.Lag > 0 && tip.Number > v.faults.Lag {
		if b := v.chain.canonAtLocked(tip.Number - v.faults.Lag); b != nil {
			tip = b
		}
	}
	if f := v.faults; f.HeadDelay > 0 || f.HeadJitter > 0 {
		now := time.Now()
		for tip.Parent != nil && tip.Number > v.tip.Number && now.Before(tip.MintedAt.Add(v.serveDelayLocked(tip))) {
			tip = tip.Parent
		}
	}
	return tip
}

// serveDelayLocked is how long after b's mint the vendor serves it:
// HeadDelay plus b's HeadJitter share, the same at every call.
func (v *Vendor) serveDelayLocked(b *Block) time.Duration {
	d := v.faults.HeadDelay
	if j := v.faults.HeadJitter; j > 0 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(v.ID))
		_, _ = h.Write(b.Hash[:])
		d += time.Duration(h.Sum64() % uint64(j+1))
	}
	return d
}

// tagTipLocked is the block the latest tag names: the tip, or with
// TagDelay its newest ancestor served at least that long ago.
func (v *Vendor) tagTipLocked() *Block {
	b := v.tip
	if d := v.faults.TagDelay; d > 0 {
		now := time.Now()
		for b.Parent != nil && now.Before(b.MintedAt.Add(v.serveDelayLocked(b)+d)) {
			b = b.Parent
		}
	}
	return b
}

// servesLocked reports whether the vendor's block readers serve b, a block
// its branch holds, by number or hash: with BlockLag, only once its tag
// named b that long ago.
func (v *Vendor) servesLocked(b *Block) bool {
	return v.faults.BlockLag == 0 || !time.Now().Before(b.MintedAt.Add(v.serveDelayLocked(b)+v.faults.BlockLag))
}

func (v *Vendor) setTipLocked(b *Block) {
	v.tip = b
	for a, i := b, 0; a != nil && !v.seen[a.Hash] && i < 4096; a, i = a.Parent, i+1 {
		v.seen[a.Hash] = true
	}
}

// followLocked moves the vendor to its target and adds the pushes of its
// new tip.
func (v *Vendor) followLocked(out []push) []push {
	target := v.targetLocked()
	if target == v.tip {
		return out
	}
	v.setTipLocked(target)
	if v.faults.Held {
		return out
	}
	return v.headPushesLocked(out)
}

// headPushesLocked adds the pushes of the vendor's tip on its newHeads
// subscriptions; with PushDelay they leave on their own timer instead.
func (v *Vendor) headPushesLocked(out []push) []push {
	if !v.WS || v.faults.Down || v.faults.SilentHeads {
		return out
	}
	raw := v.blockJSON(v.tip)
	if v.faults.WrongHashes {
		raw = ForgeHash(raw)
	}
	var mine []push
	for w := range v.conns {
		for sub := range w.heads {
			mine = append(mine, push{w, sub, raw})
		}
	}
	if v.faults.WrongHashes && len(mine) > 0 {
		v.forgedHeads.Add(1)
	}
	if d := v.faults.PushDelay; d > 0 && len(mine) > 0 {
		time.AfterFunc(d, func() { writePushes(mine) })
		return out
	}
	return append(out, mine...)
}

// blockJSON is b as the vendor serves it: Bare under BareHeaders.
func (v *Vendor) blockJSON(b *Block) json.RawMessage {
	if v.faults.BareHeaders {
		return Bare(b.JSON())
	}
	return b.JSON()
}

// pendingPushesLocked adds b's transactions on the vendor's pending
// subscriptions; with PendingNoise a quarter are dropped and a quarter
// sent twice.
func (v *Vendor) pendingPushesLocked(b *Block, out []push) []push {
	if !v.WS || v.faults.Down || v.faults.SilentPending {
		return out
	}
	c := v.chain
	for i := range b.txs {
		h := txHash(b.Hash, i)
		for w := range v.conns {
			for sub := range w.pending {
				times := 1
				if c.cfg.PendingNoise {
					times = []int{0, 2, 1, 1}[c.noise.IntN(4)]
				}
				for range times {
					out = append(out, push{w, sub, h.Hex()})
					c.pushed[h] = true
				}
			}
		}
	}
	return out
}

type rpcError struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    interface{} `json:"data,omitempty"`
}

func reply(id interface{}, res interface{}, e *rpcError) map[string]interface{} {
	out := map[string]interface{}{"jsonrpc": "2.0", "id": id}
	if e != nil {
		out["error"] = e
	} else {
		out["result"] = res
	}
	return out
}

func (v *Vendor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := v.Faults()
	if f.Down {
		http.Error(w, "vendor down", http.StatusServiceUnavailable)
		return
	}
	if f.Forbidden {
		body, _ := io.ReadAll(r.Body)
		if pollsLatest(body) {
			v.forbiddenLatest.Add(1)
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, forbiddenPage)
		return
	}
	if websocket.IsWebSocketUpgrade(r) {
		v.serveWS(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if f.Throttled {
		v.throttled.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(reply(nil, nil, &rpcError{Code: -32005, Message: "rate limit exceeded"}))
		return
	}
	batch := bytes.HasPrefix(bytes.TrimSpace(body), []byte("["))
	var reqs []map[string]interface{}
	if batch {
		_ = json.Unmarshal(body, &reqs)
	} else {
		var req map[string]interface{}
		_ = json.Unmarshal(body, &req)
		reqs = []map[string]interface{}{req}
	}
	if f.TxReceiptsDown && v.refusesTxLookups(reqs) {
		http.Error(w, "transaction index unavailable", http.StatusServiceUnavailable)
		return
	}
	if f.PrunedForbidden && v.prunedAny(reqs) {
		v.prunedRefused.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, forbiddenPage)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	out := make([]map[string]interface{}, 0, len(reqs))
	for _, req := range reqs {
		method, _ := req["method"].(string)
		params, _ := req["params"].([]interface{})
		res, e := v.answer(method, params)
		out = append(out, reply(req["id"], res, e))
	}
	if batch {
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	_ = json.NewEncoder(w).Encode(out[0])
}

const forbiddenPage = "<html>\n<head><title>403 Forbidden</title></head>\n<body>\n<center><h1>403 Forbidden</h1></center>\n</body>\n</html>\n"

// prunedAny reports whether any of reqs asks for history the Pruned fault
// drops.
func (v *Vendor) prunedAny(reqs []map[string]interface{}) bool {
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	for _, req := range reqs {
		method, _ := req["method"].(string)
		params, _ := req["params"].([]interface{})
		if v.prunedLocked(method, params) {
			return true
		}
	}
	return false
}

// refusesTxLookups reports whether reqs ask a transaction lookup, which the
// TxReceiptsDown fault fails as a whole HTTP 503; it counts each refused call.
func (v *Vendor) refusesTxLookups(reqs []map[string]interface{}) bool {
	asks := false
	for _, req := range reqs {
		method, _ := req["method"].(string)
		asks = asks || method == "eth_getTransactionReceipt" || method == "eth_getTransactionByHash"
	}
	if !asks {
		return false
	}
	v.chain.mu.Lock()
	defer v.chain.mu.Unlock()
	for _, req := range reqs {
		method, _ := req["method"].(string)
		v.calls.Add(1)
		v.methodCalls[method]++
	}
	return true
}

// prunedLocked reports whether a call asks for a block more than
// Faults.Pruned below the vendor's head, or for something in one.
func (v *Vendor) prunedLocked(method string, params []interface{}) bool {
	depth := v.faults.Pruned
	if depth == 0 || v.tip.Number <= depth {
		return false
	}
	floor := v.tip.Number - depth
	byNumber := func(s string) bool {
		n, ok := parseNumber(s)
		return s == "earliest" || ok && n < floor
	}
	byHash := func(s string) bool {
		h, ok := parseHash(s)
		b := v.chain.byHash[h]
		return ok && b != nil && b.Number < floor
	}
	first, _ := firstString(params)
	switch method {
	case "eth_getBlockByNumber", "eth_getBlockTransactionCountByNumber":
		return byNumber(first)
	case "eth_getBlockByHash", "eth_getBlockReceipts":
		return byHash(first)
	case "eth_getTransactionReceipt", "eth_getTransactionByHash":
		h, ok := parseHash(first)
		tx, found := v.chain.byTx[h]
		return ok && found && tx.b.Number < floor
	case "eth_getLogs":
		if len(params) == 0 {
			return false
		}
		q, _ := params[0].(map[string]interface{})
		if s, ok := q["blockHash"].(string); ok {
			return byHash(s)
		}
		s, ok := q["fromBlock"].(string)
		return ok && byNumber(s)
	case "eth_call":
		if len(params) < 2 {
			return false
		}
		switch ref := params[1].(type) {
		case string:
			return byNumber(ref)
		case map[string]interface{}:
			if s, ok := ref["blockNumber"].(string); ok {
				return byNumber(s)
			}
			s, _ := ref["blockHash"].(string)
			return byHash(s)
		}
	}
	return false
}

// pollsLatest reports whether body, a JSON-RPC request or batch, holds an
// eth_getBlockByNumber(latest).
func pollsLatest(body []byte) bool {
	type call struct {
		Method string        `json:"method"`
		Params []interface{} `json:"params"`
	}
	var calls []call
	if err := json.Unmarshal(body, &calls); err != nil {
		var one call
		if json.Unmarshal(body, &one) != nil {
			return false
		}
		calls = []call{one}
	}
	for _, c := range calls {
		if c.Method == "eth_getBlockByNumber" && len(c.Params) > 0 && c.Params[0] == "latest" {
			return true
		}
	}
	return false
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (v *Vendor) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	v.connects.Add(1)
	wc := &wsConn{c: conn, pushes: make(chan interface{}, wsPushQueue), done: make(chan struct{}),
		heads: make(map[string]bool), pending: make(map[string]bool)}
	go wc.writePushes()
	c := v.chain
	c.mu.Lock()
	v.conns[wc] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(v.conns, wc)
		c.mu.Unlock()
		close(wc.done)
		_ = conn.Close()
	}()
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var req map[string]interface{}
		if json.Unmarshal(msg, &req) != nil {
			continue
		}
		go v.handleWS(wc, req)
	}
}

func (v *Vendor) handleWS(wc *wsConn, req map[string]interface{}) {
	method, _ := req["method"].(string)
	params, _ := req["params"].([]interface{})
	f := v.Faults()
	c := v.chain
	var res interface{}
	var e *rpcError
	switch {
	case f.Throttled:
		v.throttled.Add(1)
		e = &rpcError{Code: -32005, Message: "rate limit exceeded"}
	case method == "eth_subscribe":
		topic, _ := firstString(params)
		sub := fmt.Sprintf("0x%x", v.subSeq.Add(1))
		c.mu.Lock()
		_, open := v.conns[wc]
		switch {
		case topic == "newHeads" && f.NoNewHeads:
			v.headsRefused.Add(1)
			e = &rpcError{Code: -32601, Message: "notifications not supported"}
		case topic == "newHeads":
			v.headsSubs.Add(1)
			if open {
				wc.heads[sub] = true
			}
		case topic == "newPendingTransactions":
			v.pendingSubs.Add(1)
			if open {
				wc.pending[sub] = true
			}
		case topic == "logs":
			v.logsSubs.Add(1)
		default:
			e = &rpcError{Code: -32602, Message: "unknown subscription " + topic}
		}
		c.mu.Unlock()
		res = sub
	case method == "eth_unsubscribe":
		sub, _ := firstString(params)
		c.mu.Lock()
		delete(wc.heads, sub)
		delete(wc.pending, sub)
		c.mu.Unlock()
		res = true
	default:
		res, e = v.answer(method, params)
	}
	if wc.write(reply(req["id"], res, e)) != nil {
		_ = wc.c.Close()
	}
}

func firstString(params []interface{}) (string, bool) {
	if len(params) == 0 {
		return "", false
	}
	s, ok := params[0].(string)
	return s, ok
}

func parseHash(s string) (Hash, bool) {
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	if len(s) != 64 {
		return Hash{}, false
	}
	return gethcommon.HexToHash(s), true
}

func parseNumber(s string) (uint64, bool) {
	var n uint64
	if _, err := fmt.Sscanf(strings.ToLower(s), "0x%x", &n); err != nil {
		return 0, false
	}
	return n, true
}

// byNumberLocked walks the vendor's own branch down to n.
func (v *Vendor) byNumberLocked(n uint64) *Block {
	if b := v.atOrBelowLocked(n); b != nil && b.Number == n {
		return b
	}
	return nil
}

// atOrBelowLocked is the highest block of the vendor's own branch at or
// below n.
func (v *Vendor) atOrBelowLocked(n uint64) *Block {
	b := v.tip
	for b != nil && b.Number > n {
		b = b.Parent
	}
	return b
}

// leadsLocked reports whether the vendor answers b's receipts ahead of b
// itself (ReceiptsLead): b is canonical and its serve time, less the lead,
// has passed.
func (v *Vendor) leadsLocked(b *Block) bool {
	lead := v.faults.ReceiptsLead
	return lead > 0 && v.chain.canonAtLocked(b.Number) == b && !time.Now().Before(b.MintedAt.Add(v.serveDelayLocked(b)-lead))
}

// answer serves one JSON-RPC call from the vendor's view and faults.
func (v *Vendor) answer(method string, params []interface{}) (interface{}, *rpcError) {
	v.calls.Add(1)
	v.chain.mu.Lock()
	v.methodCalls[method]++
	v.chain.mu.Unlock()
	if method == "eth_getBlockReceipts" {
		if res, ok := v.trapped(params); ok {
			return res, nil
		}
	}
	if d := v.delay(method, params); d > 0 {
		v.slowAnswers.Add(1)
		time.Sleep(d)
	}
	c := v.chain
	c.mu.Lock()
	var held chan struct{}
	switch method {
	case "eth_chainId":
		held = v.held
	case "eth_blockNumber", "eth_getBlockByNumber", "eth_getBlockByHash":
		held = v.blocksHeld
	}
	c.mu.Unlock()
	if held != nil {
		<-held
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f := v.faults
	if f.Capacity {
		v.capacityRefused.Add(1)
		return nil, &rpcError{Code: -32005, Message: "compute units exceeded"}
	}
	if v.prunedLocked(method, params) {
		v.prunedRefused.Add(1)
		if method == "eth_getLogs" {
			return []map[string]interface{}{}, nil
		}
		return nil, nil
	}
	switch method {
	case "eth_chainId":
		id := c.cfg.ChainID
		if f.WrongChainID {
			id++
		}
		return hexU(uint64(id)), nil
	case "net_version":
		return fmt.Sprint(c.cfg.ChainID), nil
	case "eth_syncing":
		if f.Syncing {
			return map[string]interface{}{"startingBlock": hexU(c.canon[0].Number), "currentBlock": hexU(v.tip.Number),
				"highestBlock": hexU(c.tipLocked().Number + 1000)}, nil
		}
		return false, nil
	case "eth_blockNumber":
		return hexU(v.tagTipLocked().Number + f.Ahead), nil
	case "eth_call":
		return v.callLocked(params)
	case "eth_getBalance":
		// Every address holds, at a block, that block's number in wei, so
		// a balance read tells which block it executed at.
		at, e := v.stateAtLocked(params, 1)
		if e != nil {
			return nil, e
		}
		return hexU(at.Number), nil
	case "eth_getBlockByHash":
		hs, _ := firstString(params)
		h, ok := parseHash(hs)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "invalid hash"}
		}
		if f.NullHeld || !v.seen[h] || !v.servesLocked(c.byHash[h]) {
			return nil, nil
		}
		return v.blockJSON(c.byHash[h]), nil
	case "eth_getBlockByNumber":
		tag, _ := firstString(params)
		var b *Block
		switch tag {
		case "latest", "pending":
			v.latestCalls = append(v.latestCalls, LatestCall{At: time.Now(), Refused: f.RefuseLatest})
			if f.RefuseLatest {
				return nil, &rpcError{Code: -32000, Message: "latest block tag not supported"}
			}
			tip := v.tagTipLocked()
			if f.Ahead > 0 {
				return WithNumber(v.blockJSON(tip), tip.Number+f.Ahead), nil
			}
			b = tip
		case "finalized", "safe":
			if c.cfg.NoFinalized || f.NoFinalized {
				return nil, &rpcError{Code: -32602, Message: "invalid block number tag " + tag}
			}
			if f.RefuseFinalized {
				return nil, &rpcError{Code: -32000, Message: tag + " block tag not supported"}
			}
			depth := uint64(FinalizedLag)
			if f.FinalityDepth > 0 {
				depth = f.FinalityDepth
			}
			// A finalized epoch that is a null round names the block below it,
			// as Lotus does.
			b = v.atOrBelowLocked(c.finalizedLocked(v.tip.Number, depth))
		case "earliest":
			b = c.canon[0]
		default:
			n, ok := parseNumber(tag)
			if !ok {
				return nil, &rpcError{Code: -32602, Message: "invalid block number"}
			}
			full := len(params) > 1 && params[1] == true
			v.numberCalls[n] = append(v.numberCalls[n], numberCall{at: time.Now(), full: full})
			if f.NullHeld {
				return nil, nil
			}
			if b = v.byNumberLocked(n); b != nil && !v.servesLocked(b) {
				b = nil
			}
			if b == nil && c.cfg.Lotus {
				if n > v.tagTipLocked().Number {
					return nil, &rpcError{Code: 1, Message: "requested a future epoch (beyond 'latest')"}
				}
				if v.atOrBelowLocked(n) != nil {
					return nil, &rpcError{Code: 12, Message: fmt.Sprintf("requested epoch was a null round (%d)", n), Data: n}
				}
			}
		}
		if b == nil {
			return nil, nil
		}
		return v.blockJSON(b), nil
	case "eth_getBlockReceipts":
		v.receiptsCalls.Add(1)
		hs, _ := firstString(params)
		h, ok := parseHash(hs)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "invalid block hash"}
		}
		v.receipts[h]++
		switch {
		case f.NoReceipts:
			return nil, &rpcError{Code: -32601, Message: "the method eth_getBlockReceipts does not exist/is not available"}
		case f.ReceiptsDown || c.failingLocked(h):
			return nil, &rpcError{Code: -32603, Message: "receipts unavailable"}
		}
		b := c.byHash[h]
		if b == nil || !v.seen[h] || f.NullHeld || f.NullReceipts {
			return nil, nil
		}
		drop := 0
		if f.TruncReceipts {
			drop = 10
		}
		if drop == 0 && !f.WrongBloom && !f.OffBloom && !f.ForgedLog && !f.ParentHash {
			v.served[h] = true
		}
		rs := b.receipts(f.WrongBloom, f.OffBloom, drop, f.ForgedLog)
		if f.ParentHash {
			for _, r := range rs {
				r["blockHash"] = b.ParentHash().Hex()
			}
		}
		return rs, nil
	case "eth_getTransactionReceipt", "eth_getTransactionByHash":
		hs, _ := firstString(params)
		h, ok := parseHash(hs)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "invalid transaction hash"}
		}
		tx, ok := c.byTx[h]
		if !ok || f.NullHeld || v.byNumberLocked(tx.b.Number) != tx.b && !v.leadsLocked(tx.b) {
			return nil, nil
		}
		if method == "eth_getTransactionByHash" {
			return tx.b.Tx(tx.i), nil
		}
		return tx.b.Receipt(tx.i), nil
	case "eth_getLogs":
		v.logsCalls.Add(1)
		if f.LogsDown {
			return nil, &rpcError{Code: -32603, Message: "logs unavailable"}
		}
		return v.logsLocked(params)
	case "eth_getBlockTransactionCountByNumber":
		tag, _ := firstString(params)
		n, ok := parseNumber(tag)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "invalid block number"}
		}
		b := v.byNumberLocked(n)
		if b == nil {
			return nil, nil
		}
		return hexU(uint64(len(b.txs))), nil
	}
	return "0x0", nil
}

// delay is how long the vendor's Slow faults hold an answer to method.
func (v *Vendor) delay(method string, params []interface{}) time.Duration {
	c := v.chain
	c.mu.Lock()
	defer c.mu.Unlock()
	f := v.faults
	d := f.Slow
	switch method {
	case "eth_getBlockReceipts", "eth_getLogs":
		d += f.SlowReceipts
	case "eth_getTransactionReceipt", "eth_getTransactionByHash":
		d += f.SlowTxReceipts
	case "eth_getBlockByHash":
		d += f.SlowHistory
	case "eth_getBlockByNumber":
		tag, _ := firstString(params)
		if n, ok := parseNumber(tag); ok && n < v.tip.Number {
			d += f.SlowHistory
		}
	}
	return d
}

// trapped answers a block's first receipts call while the chain's trap is
// set: after the trap's hold, with zero logsBlooms.
func (v *Vendor) trapped(params []interface{}) (interface{}, bool) {
	hs, _ := firstString(params)
	h, ok := parseHash(hs)
	if !ok {
		return nil, false
	}
	c := v.chain
	c.mu.Lock()
	tr, b := c.traps[h], c.byHash[h]
	if tr != nil && tr.AnsweredAt.IsZero() {
		tr.During++
	}
	if c.trapHold == 0 || tr != nil || b == nil || len(b.txs) == 0 || !v.seen[h] || v.faults.Down || v.faults.NoReceipts {
		c.mu.Unlock()
		return nil, false
	}
	tr = &Trap{}
	c.traps[h] = tr
	hold := c.trapHold
	c.mu.Unlock()
	time.Sleep(hold)
	c.mu.Lock()
	defer c.mu.Unlock()
	tr.AnsweredAt = time.Now()
	v.receipts[h]++
	v.receiptsCalls.Add(1)
	return b.receipts(true, false, 0, false), true
}

// Multicall3 and its getBlockNumber() selector: the call returns the
// number of the block it executes at, its parent chain's on a Nitro chain.
// ArbSys and its arbBlockNumber() selector: the chain's own number, on a
// Nitro chain only.
var (
	Multicall3        = gethcommon.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")
	GetBlockNumberSig = "0x42cbb15c"
	ArbSys            = gethcommon.HexToAddress("0x0000000000000000000000000000000000000064")
	ArbBlockNumberSig = "0xa3b1b31d"
)

// ParentNumber is a Nitro chain's parent-chain height when the chain is at
// n: far below n, as Ethereum's is below Arbitrum Nova's.
func ParentNumber(n uint64) uint64 { return n / 4 }

// callLocked answers eth_call: Multicall3 getBlockNumber() and ArbSys
// arbBlockNumber() at the block the call names (latest, a number, or an
// EIP-1898 object) on the vendor's branch; ArbSys off Nitro "0x", as a
// call to an address with no code; any other call "0x0".
func (v *Vendor) callLocked(params []interface{}) (interface{}, *rpcError) {
	if len(params) == 0 {
		return nil, &rpcError{Code: -32602, Message: "missing call"}
	}
	tx, _ := params[0].(map[string]interface{})
	to, _ := tx["to"].(string)
	data, _ := tx["data"].(string)
	if data == "" {
		data, _ = tx["input"].(string)
	}
	multicall := strings.EqualFold(to, Multicall3.Hex()) && strings.EqualFold(data, GetBlockNumberSig)
	arbSys := strings.EqualFold(to, ArbSys.Hex()) && strings.EqualFold(data, ArbBlockNumberSig)
	switch {
	case arbSys && !v.chain.cfg.Nitro:
		return "0x", nil
	case !multicall && !arbSys:
		return "0x0", nil
	}
	at, e := v.stateAtLocked(params, 1)
	if e != nil {
		return nil, e
	}
	n := at.Number
	if multicall && v.chain.cfg.Nitro {
		n = ParentNumber(n)
	}
	return fmt.Sprintf("0x%064x", n), nil
}

// stateAtLocked is the block on the vendor's branch whose state a call
// with block reference params[i] reads: latest (or none) its tip, StaleState
// below it; a number or an EIP-1898 object its block, "header not found"
// when the vendor has none.
func (v *Vendor) stateAtLocked(params []interface{}, i int) (*Block, *rpcError) {
	at := v.tip
	if s := v.faults.StaleState; s > 0 {
		at = v.byNumberLocked(max(v.tip.Number, v.chain.canon[0].Number+s) - s)
	}
	if len(params) > i {
		switch ref := params[i].(type) {
		case string:
			switch ref {
			case "latest", "pending":
			default:
				n, ok := parseNumber(ref)
				if !ok {
					return nil, &rpcError{Code: -32602, Message: "invalid block number"}
				}
				at = v.byNumberLocked(n)
			}
		case map[string]interface{}:
			if s, ok := ref["blockNumber"].(string); ok {
				n, _ := parseNumber(s)
				at = v.byNumberLocked(n)
			} else if s, ok := ref["blockHash"].(string); ok {
				h, _ := parseHash(s)
				if at = v.chain.byHash[h]; at != nil && !v.seen[h] {
					at = nil
				}
			}
		}
	}
	if at == nil {
		return nil, &rpcError{Code: -32000, Message: "header not found"}
	}
	return at, nil
}

// logsLocked answers eth_getLogs by blockHash or by range on the vendor's
// branch, with the filter's address and topics.
func (v *Vendor) logsLocked(params []interface{}) (interface{}, *rpcError) {
	q, _ := params[0].(map[string]interface{})
	if q == nil {
		return nil, &rpcError{Code: -32602, Message: "invalid filter"}
	}
	var blocks []*Block
	if hs, ok := q["blockHash"].(string); ok {
		h, ok := parseHash(hs)
		if !ok {
			return nil, &rpcError{Code: -32602, Message: "invalid block hash"}
		}
		if v.chain.failingLocked(h) {
			return nil, &rpcError{Code: -32603, Message: "logs unavailable"}
		}
		b := v.chain.byHash[h]
		if b == nil || !v.seen[h] {
			return nil, &rpcError{Code: -32000, Message: "unknown block"}
		}
		if v.logsIndexedLocked(b) {
			blocks = []*Block{b}
		}
	} else {
		from, to := v.tip.Number, v.tip.Number
		if s, ok := q["fromBlock"].(string); ok && s != "latest" {
			from, _ = parseNumber(s)
		}
		if s, ok := q["toBlock"].(string); ok && s != "latest" {
			to, _ = parseNumber(s)
		}
		for n := from; n <= to && n <= v.tip.Number; n++ {
			if b := v.byNumberLocked(n); b != nil && v.logsIndexedLocked(b) {
				blocks = append(blocks, b)
			}
		}
	}
	addrs, topics := queryOf(q)
	out := []map[string]interface{}{}
	for _, b := range blocks {
		logs := b.Logs()
		if v.faults.CapLogs && b.lastLogCovered() {
			logs = logs[:len(logs)-1]
			v.cappedLogs.Add(1)
		}
		for _, l := range logs {
			if matchQuery(l, addrs, topics) {
				out = append(out, l.json())
			}
		}
	}
	return out, nil
}

// logsIndexedLocked reports whether the vendor's log index holds b's logs:
// LogsLag after its tag names b.
func (v *Vendor) logsIndexedLocked(b *Block) bool {
	return v.faults.LogsLag == 0 || !time.Now().Before(b.MintedAt.Add(v.serveDelayLocked(b)+v.faults.LogsLag))
}

// queryOf parses a filter's address (one or a list) and positional topics
// (null, one, or a list each), as geth does.
func queryOf(q map[string]interface{}) (map[gethcommon.Address]bool, []map[Hash]bool) {
	var addrs map[gethcommon.Address]bool
	add := func(s interface{}) {
		if str, ok := s.(string); ok {
			addrs[gethcommon.HexToAddress(str)] = true
		}
	}
	switch a := q["address"].(type) {
	case string:
		addrs = map[gethcommon.Address]bool{}
		add(a)
	case []interface{}:
		addrs = map[gethcommon.Address]bool{}
		for _, s := range a {
			add(s)
		}
	}
	var topics []map[Hash]bool
	ts, _ := q["topics"].([]interface{})
	for _, t := range ts {
		switch t := t.(type) {
		case string:
			topics = append(topics, map[Hash]bool{gethcommon.HexToHash(t): true})
		case []interface{}:
			set := map[Hash]bool{}
			for _, s := range t {
				if str, ok := s.(string); ok {
					set[gethcommon.HexToHash(str)] = true
				}
			}
			topics = append(topics, set)
		default:
			topics = append(topics, nil)
		}
	}
	return addrs, topics
}

func matchQuery(l Log, addrs map[gethcommon.Address]bool, topics []map[Hash]bool) bool {
	if addrs != nil && !addrs[l.Address] {
		return false
	}
	if len(topics) > len(l.Topics) {
		return false
	}
	for i, set := range topics {
		if len(set) > 0 && !set[l.Topics[i]] {
			return false
		}
	}
	return true
}
