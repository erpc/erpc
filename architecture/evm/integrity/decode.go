package integrity

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/erpc/erpc/architecture/evm/logfilter"
	"github.com/erpc/erpc/common"
)

// Lowercased method names this package understands. Checks reference these and
// the engine matches the request method (lowercased) against them.
const (
	MethodGetBlockByNumber      = "eth_getblockbynumber"
	MethodGetBlockByHash        = "eth_getblockbyhash"
	MethodGetHeaderByNumber     = "eth_getheaderbynumber"
	MethodGetHeaderByHash       = "eth_getheaderbyhash"
	MethodGetBlockReceipts      = "eth_getblockreceipts"
	MethodGetTransactionReceipt = "eth_gettransactionreceipt"
	MethodGetLogs               = "eth_getlogs"
	MethodGetTransactionByHash  = "eth_gettransactionbyhash"
	MethodTraceBlockByNumber    = "debug_traceblockbynumber"
	MethodTraceBlockByHash      = "debug_traceblockbyhash"
	MethodTraceTransaction      = "debug_tracetransaction"
)

// Log is the lightweight view of a single EVM log. Only fields the checks read
// are modeled; everything else is ignored on decode.
type Log struct {
	Address          string   `json:"address"`
	Topics           []string `json:"topics"`
	Data             string   `json:"data"`
	BlockHash        string   `json:"blockHash"`
	BlockNumber      string   `json:"blockNumber"`
	TransactionHash  string   `json:"transactionHash"`
	TransactionIndex string   `json:"transactionIndex"`
	LogIndex         string   `json:"logIndex"`
	Removed          bool     `json:"removed"`
}

// Receipt is the lightweight view of a transaction receipt.
type Receipt struct {
	BlockHash         string `json:"blockHash"`
	BlockNumber       string `json:"blockNumber"`
	TransactionHash   string `json:"transactionHash"`
	TransactionIndex  string `json:"transactionIndex"`
	LogsBloom         string `json:"logsBloom"`
	ContractAddress   string `json:"contractAddress"`
	Status            string `json:"status"`
	CumulativeGasUsed string `json:"cumulativeGasUsed"`
	GasUsed           string `json:"gasUsed"`
	Type              string `json:"type"`
	Logs              []Log  `json:"logs"`
}

// Tx is the lightweight view of a transaction.
type Tx struct {
	Hash             string `json:"hash"`
	From             string `json:"from"`
	To               string `json:"to"`
	Gas              string `json:"gas"`
	BlockHash        string `json:"blockHash"`
	BlockNumber      string `json:"blockNumber"`
	TransactionIndex string `json:"transactionIndex"`
}

// Header is the lightweight view of a block header plus its raw transactions
// (which may be hash strings or full objects, hence []any).
type Header struct {
	Hash             string `json:"hash"`
	ParentHash       string `json:"parentHash"`
	StateRoot        string `json:"stateRoot"`
	TransactionsRoot string `json:"transactionsRoot"`
	ReceiptsRoot     string `json:"receiptsRoot"`
	LogsBloom        string `json:"logsBloom"`
	Number           string `json:"number"`
	// Consensus-regime fields: constants a chain's consensus fixes (no uncles,
	// zero difficulty/nonce under PoS). Which of them apply is per-architecture.
	Sha3Uncles string `json:"sha3Uncles"`
	Difficulty string `json:"difficulty"`
	Nonce      string `json:"nonce"`
	// EIP-4844 blob accounting. Only the granularity of blobGasUsed is checked;
	// the excess-blob-gas UPDATE RULE is deliberately not modelled (see
	// HeaderInvariants.BlobGasMultiple).
	BlobGasUsed string `json:"blobGasUsed"`
	// Consecutive-header fields: only meaningful against the PARENT header, so
	// they are used exclusively by checks that run over a verified contiguous
	// chain segment (see ChainSegment).
	Timestamp       string `json:"timestamp"`
	GasLimit        string `json:"gasLimit"`
	GasUsed         string `json:"gasUsed"`
	BaseFeePerGas   string `json:"baseFeePerGas"`
	RawTransactions []any  `json:"transactions"`
}

// Decoded is a response result decoded once into normalized EVM views. Each
// accessor decodes lazily on first use and caches the result, so a check that
// needs logs and a check that needs receipts share a single parse. Decode
// errors yield empty views (an absent/garbled section is not, by itself, a
// violation — the schema-conformance check owns that judgment).
type Decoded struct {
	method string
	raw    []byte

	// reqParams are the originating request's JSON-RPC params, for checks that
	// must reproduce request semantics (e.g. the eth_getLogs filter). Nil when
	// the caller didn't provide them.
	reqParams []any

	header   *Header
	txs      []Tx
	receipts []Receipt
	logs     []Log

	filter     *logfilter.LogsFilter
	filterDone bool

	blockTraces   []TraceEntry
	blockTracesOK bool
	callTrace     *CallFrame

	headerDone, txsDone, receiptsDone, logsDone bool
	blockTracesDone, callTraceDone              bool
}

func newDecoded(method string, raw []byte) *Decoded {
	return &Decoded{method: method, raw: raw}
}

// LogsFilter returns the parsed eth_getLogs request filter, or nil when the
// request params are unavailable/unparseable (callers must skip, not reject).
func (d *Decoded) LogsFilter() *logfilter.LogsFilter {
	if !d.filterDone {
		d.filter = logfilter.Parse(d.reqParams)
		d.filterDone = true
	}
	return d.filter
}

// BlockNumber returns the response's block number (best-effort, from the header,
// then a receipt, then a log), or -1 if none is present/parseable. Used to look
// up finality for reorg-sensitive verdicts.
func (d *Decoded) BlockNumber() int64 {
	var s string
	if h := d.Header(); h != nil {
		s = h.Number
	}
	if s == "" {
		if r := d.Receipts(); len(r) > 0 {
			s = r[0].BlockNumber
		}
	}
	if s == "" {
		if l := d.Logs(); len(l) > 0 {
			s = l[0].BlockNumber
		}
	}
	if s == "" {
		return -1
	}
	n, err := common.HexToInt64(s)
	if err != nil {
		return -1
	}
	return n
}

// BlockRef returns the most precise block reference available for force-fetching
// the canonical aggregate: the block hash if present (immutable, reorg-proof),
// else the block number hex.
func (d *Decoded) BlockRef() string {
	if h := d.Header(); h != nil && h.Hash != "" {
		return h.Hash
	}
	if r := d.Receipts(); len(r) > 0 {
		if r[0].BlockHash != "" {
			return r[0].BlockHash
		}
		return r[0].BlockNumber
	}
	if l := d.Logs(); len(l) > 0 {
		if l[0].BlockHash != "" {
			return l[0].BlockHash
		}
		return l[0].BlockNumber
	}
	return ""
}

// Header returns the block header for block methods, or nil otherwise.
func (d *Decoded) Header() *Header {
	if d.headerDone {
		return d.header
	}
	d.headerDone = true
	switch d.method {
	case MethodGetBlockByNumber, MethodGetBlockByHash, MethodGetHeaderByNumber, MethodGetHeaderByHash:
		d.header, _ = DecodeHeader(d.raw)
	}
	return d.header
}

// DecodeHeader decodes a block header. Its timestamp is set as hex when
// JSONTimestamp reads it, so checks judge a header whose node sends it as
// an integer; another string stays as sent, for the checks to skip.
func DecodeHeader(raw []byte) (*Header, error) {
	var j struct {
		Header
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if err := common.SonicCfg.Unmarshal(raw, &j); err != nil {
		return nil, err
	}
	h := &j.Header
	if ts, ok := JSONTimestamp(j.Timestamp); ok {
		h.Timestamp = "0x" + strconv.FormatInt(ts, 16)
	} else if len(j.Timestamp) > 0 && j.Timestamp[0] == '"' {
		_ = common.SonicCfg.Unmarshal(j.Timestamp, &h.Timestamp)
	}
	return h, nil
}

// JSONTimestamp reads a JSON block timestamp as eRPC has always read it: a
// hex or decimal string, or a JSON integer; ok is false for anything else
// or a negative value.
func JSONTimestamp(raw json.RawMessage) (int64, bool) {
	s := string(raw)
	if n := len(raw); n >= 2 && raw[0] == '"' && raw[n-1] == '"' {
		s = s[1 : n-1]
	}
	ts, err := ParseTimestamp(s)
	return ts, err == nil && ts >= 0
}

// ParseTimestamp parses a block timestamp string: hex (0x...) or decimal.
func ParseTimestamp(s string) (int64, error) {
	if strings.HasPrefix(s, "0x") {
		return common.HexToInt64(s)
	}
	return strconv.ParseInt(s, 10, 64)
}

// Receipts returns the receipts carried by the response: the array for
// eth_getBlockReceipts, or a one-element slice for eth_getTransactionReceipt.
func (d *Decoded) Receipts() []Receipt {
	if d.receiptsDone {
		return d.receipts
	}
	d.receiptsDone = true
	switch d.method {
	case MethodGetBlockReceipts:
		_ = common.SonicCfg.Unmarshal(d.raw, &d.receipts)
	case MethodGetTransactionReceipt:
		var r Receipt
		if err := common.SonicCfg.Unmarshal(d.raw, &r); err == nil {
			d.receipts = []Receipt{r}
		}
	}
	return d.receipts
}

// Logs returns the logs carried by the response: the array for eth_getLogs, or
// the logs flattened across receipts for the receipt methods.
func (d *Decoded) Logs() []Log {
	if d.logsDone {
		return d.logs
	}
	d.logsDone = true
	switch d.method {
	case MethodGetLogs:
		_ = common.SonicCfg.Unmarshal(d.raw, &d.logs)
	case MethodGetBlockReceipts, MethodGetTransactionReceipt:
		for i := range d.Receipts() {
			d.logs = append(d.logs, d.receipts[i].Logs...)
		}
	}
	return d.logs
}

// Transactions returns the full transaction objects available in the response:
// the block's transactions when present as objects (eth_getBlockByNumber with
// full=true), or a one-element slice for eth_getTransactionByHash. Hash-only
// block transactions yield no entries.
func (d *Decoded) Transactions() []Tx {
	if d.txsDone {
		return d.txs
	}
	d.txsDone = true
	switch d.method {
	case MethodGetTransactionByHash:
		var t Tx
		if err := common.SonicCfg.Unmarshal(d.raw, &t); err == nil {
			d.txs = []Tx{t}
		}
	case MethodGetBlockByNumber, MethodGetBlockByHash:
		h := d.Header()
		if h == nil {
			return nil
		}
		for _, raw := range h.RawTransactions {
			obj, ok := raw.(map[string]any)
			if !ok {
				continue // hash-only entry; nothing to validate at tx level
			}
			b, err := common.SonicCfg.Marshal(obj)
			if err != nil {
				continue
			}
			var t Tx
			if err := common.SonicCfg.Unmarshal(b, &t); err == nil {
				d.txs = append(d.txs, t)
			}
		}
	}
	return d.txs
}
