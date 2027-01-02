package evm

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildValidHeaderFixture(t *testing.T, number uint64, parentHash gethcommon.Hash, nonEmptyTxRoot bool) (json.RawMessage, string, json.RawMessage) {
	t.Helper()
	txRoot := gethtypes.EmptyTxsHash
	if nonEmptyTxRoot {
		txRoot = gethcommon.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	}
	hdr := &gethtypes.Header{
		ParentHash:  parentHash,
		UncleHash:   gethtypes.EmptyUncleHash,
		Root:        gethtypes.EmptyRootHash,
		TxHash:      txRoot,
		ReceiptHash: gethtypes.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(number),
		GasLimit:    30_000_000,
		GasUsed:     21_000,
		Time:        1_700_000_000 + number,
		Extra:       []byte{},
		BaseFee:     big.NewInt(1_000_000_000),
	}
	hashHex := strings.ToLower(hdr.Hash().Hex())
	fields := map[string]any{
		"number":           hexutil.EncodeUint64(number),
		"hash":             hashHex,
		"parentHash":       strings.ToLower(hdr.ParentHash.Hex()),
		"sha3Uncles":       strings.ToLower(hdr.UncleHash.Hex()),
		"miner":            strings.ToLower(hdr.Coinbase.Hex()),
		"stateRoot":        strings.ToLower(hdr.Root.Hex()),
		"transactionsRoot": strings.ToLower(hdr.TxHash.Hex()),
		"receiptsRoot":     strings.ToLower(hdr.ReceiptHash.Hex()),
		"logsBloom":        hexutil.Encode(hdr.Bloom[:]),
		"difficulty":       hexutil.EncodeBig(hdr.Difficulty),
		"gasLimit":         hexutil.EncodeUint64(hdr.GasLimit),
		"gasUsed":          hexutil.EncodeUint64(hdr.GasUsed),
		"timestamp":        hexutil.EncodeUint64(hdr.Time),
		"extraData":        hexutil.Encode(hdr.Extra),
		"mixHash":          strings.ToLower(hdr.MixDigest.Hex()),
		"nonce":            hexutil.Encode(hdr.Nonce[:]),
		"baseFeePerGas":    hexutil.EncodeBig(hdr.BaseFee),
	}
	hdrOnly, err := json.Marshal(fields)
	require.NoError(t, err)

	fields["transactions"] = []string{"0x2222222222222222222222222222222222222222222222222222222222222222"}
	fields["uncles"] = []string{}
	fields["withdrawals"] = []any{}
	fields["size"] = "0x400"
	fields["totalDifficulty"] = "0x100"
	fields["transactionCount"] = "0x1"
	withBody, err := json.Marshal(fields)
	require.NoError(t, err)
	return hdrOnly, hashHex, withBody
}

func TestHeaderMethods_DefaultsPresenceAndClassification(t *testing.T) {
	ctx := context.Background()

	// Block reference extraction for eth_getHeaderByNumber (hex and tag) and eth_getHeaderByHash.
	numReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByNumber","params":["0x64"]}`))
	ref, bn, err := ExtractBlockReferenceFromRequest(ctx, numReq)
	require.NoError(t, err)
	assert.Equal(t, "100", ref)
	assert.Equal(t, int64(100), bn)

	tagReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByNumber","params":["latest"]}`))
	ref, bn, err = ExtractBlockReferenceFromRequest(ctx, tagReq)
	require.NoError(t, err)
	assert.Equal(t, "latest", ref)
	assert.Equal(t, int64(0), bn)

	hashHex := "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByHash","params":["` + hashHex + `"]}`))
	ref, bn, err = ExtractBlockReferenceFromRequest(ctx, hashReq)
	require.NoError(t, err)
	assert.Equal(t, hashHex, ref)
	assert.Equal(t, int64(0), bn)

	// ResultPresence treats null, {}, and scalar zeros as absent for both header methods.
	for _, method := range []string{"eth_getHeaderByNumber", "eth_getHeaderByHash"} {
		assert.Equal(t, common.ResultAbsent, common.ClassifyResultBytes(method, []byte(`null`)))
		assert.Equal(t, common.ResultAbsent, common.ClassifyResultBytes(method, []byte(`{}`)))
		assert.Equal(t, common.ResultAbsent, common.ClassifyResultBytes(method, []byte(`"0x0"`)))
		assert.Equal(t, common.ResultPresent, common.ClassifyResultBytes(method, []byte(`{"number":"0x64"}`)))
	}

	// Block-method family classification.
	assert.True(t, ReadsBlock("eth_getHeaderByNumber"))
	assert.True(t, AnswersAtOnce(numReq))
	assert.True(t, isBlockMethod("eth_getheaderbynumber"))
	assert.True(t, isBlockMethod("eth_getheaderbyhash"))

	// LatestBlockRead must stay false for eth_getHeaderByNumber so ReadLatest/seedHeadBlock
	// never stores a body-less header under an eth_getBlockByNumber cache key.
	tagReq.TakeEvmHead(&common.EvmHead{Latest: 100, LatestHash: [32]byte{1}})
	read, _ := LatestBlockRead(ctx, tagReq)
	assert.False(t, read)

	// OffViewBlock detects off-branch eth_getHeaderByNumber responses at Head.Latest.
	offHdr, _, _ := buildValidHeaderFixture(t, 100, gethcommon.HexToHash("0xaa"), false)
	jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), offHdr, nil)
	require.NoError(t, err)
	resp := common.NewNormalizedResponse().WithRequest(numReq).WithJsonRpcResponse(jrr)
	head := &common.EvmHead{Latest: 100, LatestHash: [32]byte{0xff}}
	_, off := OffViewBlock(ctx, numReq, resp, head)
	assert.True(t, off)
}

func TestHeaderMethods_IntegrityChecksRunHeaderOnlyChecks(t *testing.T) {
	ctx := context.Background()
	parent := gethcommon.HexToHash("0x0101010101010101010101010101010101010101010101010101010101010101")
	hdrOnly, hashHex, _ := buildValidHeaderFixture(t, 100, parent, true)

	cs := integrity.CheckSetForLevel(integrity.LevelAuthoritative)
	integrity.BindChainId(cs, 1)

	makeResp := func(body []byte) *common.NormalizedResponse {
		jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), body, nil)
		require.NoError(t, err)
		return common.NewNormalizedResponse().WithJsonRpcResponse(jrr)
	}

	// Non-empty transactionsRoot with NO transactions key must pass header checks cleanly
	// (transactionsRootConsistency must not run on header methods).
	resNum := integrity.Validate(ctx, integrity.Input{
		Method:   integrity.MethodGetHeaderByNumber,
		Response: makeResp(hdrOnly),
		Checks:   cs,
		Params:   []any{"0x64"},
	})
	require.NoError(t, resNum.Err)

	resHash := integrity.Validate(ctx, integrity.Input{
		Method:   integrity.MethodGetHeaderByHash,
		Response: makeResp(hdrOnly),
		Checks:   cs,
		Params:   []any{hashHex},
	})
	require.NoError(t, resHash.Err)

	// Identity mismatch on eth_getHeaderByNumber is caught.
	wrongNum := integrity.Validate(ctx, integrity.Input{
		Method:   integrity.MethodGetHeaderByNumber,
		Response: makeResp(hdrOnly),
		Checks:   cs,
		Params:   []any{"0x65"},
	})
	require.Error(t, wrongNum.Err)
	assert.Equal(t, "blockByNumberIdentity", wrongNum.RejectedCheckID)

	// Identity mismatch on eth_getHeaderByHash is caught.
	wrongHash := integrity.Validate(ctx, integrity.Input{
		Method:   integrity.MethodGetHeaderByHash,
		Response: makeResp(hdrOnly),
		Checks:   cs,
		Params:   []any{"0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
	})
	require.Error(t, wrongHash.Err)
	assert.Equal(t, "blockByHashIdentity", wrongHash.RejectedCheckID)
}

func TestChainTracker_HeldHeader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := newChainTracker(ctx, &logOnlyNetwork{}, 64, 0, "", "", "", nil, newFetchScheduler(ctx, &logOnlyNetwork{}))

	parent99 := gethcommon.HexToHash("0x9999999999999999999999999999999999999999999999999999999999999999")
	_, h100Hex, blk100WithBody := buildValidHeaderFixture(t, 100, parent99, true)
	_, h100OrphanHex, blk100Orphan := buildValidHeaderFixture(t, 100, gethcommon.HexToHash("0x8888888888888888888888888888888888888888888888888888888888888888"), false)

	c.Observe("u1", blk100WithBody, true)
	c.Observe("u2", blk100Orphan, false)
	c.Sync(ctx)

	// Pinned block lookup by number returns header JSON with all body/meta keys stripped.
	require.True(t, c.HasHeldHeader("0x64", false, false))
	raw, src, ok := c.HeldHeader("0x64", false, false)
	require.True(t, ok)
	assert.Equal(t, "local", src)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, "0x64", m["number"])
	assert.Equal(t, h100Hex, m["hash"])
	for _, dropped := range []string{"transactions", "uncles", "withdrawals", "size", "totalDifficulty", "transactionCount"} {
		assert.NotContains(t, m, dropped)
	}

	// By hash returns canonical header (both requireCanonical=false and true).
	rawH, _, ok := c.HeldHeader(h100Hex, true, true)
	require.True(t, ok)
	assert.Equal(t, string(raw), string(rawH))

	// By hash for a held orphan serves when requireCanonical=false and misses when true.
	_, _, okOrphan := c.HeldHeader(h100OrphanHex, true, false)
	assert.True(t, okOrphan)
	_, _, okOrphanCanon := c.HeldHeader(h100OrphanHex, true, true)
	assert.False(t, okOrphanCanon)

	// Completeness guard: a partial header lacking consensus roots must never answer HeldHeader.
	partialHex := testHash("a", 101)
	partialRaw := testHeader(101, partialHex, testHash("a", 100))
	c.Observe("u1", partialRaw, false)
	c.Sync(ctx)
	assert.False(t, c.HasHeldHeader(partialHex, true, false))
	_, _, okPartial := c.HeldHeader(partialHex, true, false)
	assert.False(t, okPartial)
}
