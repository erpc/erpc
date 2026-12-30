package clients

import (
	"fmt"
	"testing"

	"github.com/blockchain-data-standards/manifesto/evm"
	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrpcBdsClient_HeaderMethods(t *testing.T) {
	assert.True(t, GrpcBdsServes("eth_getHeaderByNumber"))
	assert.True(t, GrpcBdsServes("eth_getHeaderByHash"))

	const chainID = uint64(10)
	hashBytes, hashHex := hash32(0xab)
	parentBytes, parentHex := hash32(0x12)
	txHashBytes, _ := hash32(0x34)
	stateRoot, stateRootHex := hash32(0x56)
	txRoot, txRootHex := hash32(0x78)
	rcptRoot, rcptRootHex := hash32(0x9a)
	withdrawalsRoot, withdrawalsRootHex := hash32(0xbc)
	totalDiff := "100"
	txCount := uint32(1)
	l1Block := uint64(99)
	other := `{"timestampMillis":"0x1a1a8e4fb9f"}`

	makeBlockResp := func() *evm.GetBlockResponse {
		return &evm.GetBlockResponse{
			Block: &evm.BlockHeader{
				Number:           0x2a,
				Hash:             hashBytes,
				ParentHash:       parentBytes,
				StateRoot:        stateRoot,
				TransactionsRoot: txRoot,
				ReceiptsRoot:     rcptRoot,
				WithdrawalsRoot:  withdrawalsRoot,
				Size:             2048,
				TotalDifficulty:  &totalDiff,
				TransactionCount: &txCount,
				L1BlockNumber:    &l1Block,
				Timestamp:        1_700_000_000,
				GasLimit:         30_000_000,
				GasUsed:          21_000,
				OtherFields:      &other,
			},
			Transactions: [][]byte{txHashBytes},
		}
	}

	assertHeaderOnly := func(t *testing.T, result []byte) {
		t.Helper()
		var hdr map[string]interface{}
		require.NoError(t, sonic.Unmarshal(result, &hdr))
		assert.Equal(t, "0x2a", hdr["number"])
		assert.Equal(t, hashHex, hdr["hash"])
		assert.Equal(t, parentHex, hdr["parentHash"])
		assert.Equal(t, stateRootHex, hdr["stateRoot"])
		assert.Equal(t, txRootHex, hdr["transactionsRoot"])
		assert.Equal(t, rcptRootHex, hdr["receiptsRoot"])
		assert.Equal(t, withdrawalsRootHex, hdr["withdrawalsRoot"])
		assert.Equal(t, "0x63", hdr["l1BlockNumber"])
		assert.Equal(t, "0x1a1a8e4fb9f", hdr["timestampMillis"])
		for _, dropped := range []string{"transactions", "uncles", "withdrawals", "size", "totalDifficulty", "transactionCount"} {
			assert.NotContains(t, hdr, dropped, "header response must omit %s", dropped)
		}
	}

	t.Run("eth_getHeaderByNumber hex height", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: makeBlockResp()}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByNumber", `["0x2a"]`)
		require.NoError(t, err)
		require.NotNil(t, s.byNumber)
		assert.Equal(t, "0x2a", s.byNumber.BlockNumber)
		assert.False(t, s.byNumber.IncludeTransactions)
		assert.Equal(t, chainID, s.byNumber.GetChainId())
		assertHeaderOnly(t, result)
	})

	t.Run("eth_getHeaderByNumber latest tag", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: makeBlockResp()}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByNumber", `["latest"]`)
		require.NoError(t, err)
		require.NotNil(t, s.byNumber)
		assert.Equal(t, "latest", s.byNumber.BlockNumber)
		assert.False(t, s.byNumber.IncludeTransactions)
		assertHeaderOnly(t, result)
	})

	t.Run("eth_getHeaderByNumber EIP-1898 blockHash routes to GetBlockByHash", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: makeBlockResp()}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByNumber", fmt.Sprintf(`[{"blockHash":%q}]`, hashHex))
		require.NoError(t, err)
		require.NotNil(t, s.byHash)
		assert.Equal(t, hashBytes, s.byHash.BlockHash)
		assert.False(t, s.byHash.IncludeTransactions)
		assertHeaderOnly(t, result)
	})

	t.Run("eth_getHeaderByNumber nil block renders null", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: &evm.GetBlockResponse{}}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByNumber", `["0x999"]`)
		require.NoError(t, err)
		assert.Equal(t, "null", string(result))
	})

	t.Run("eth_getHeaderByHash renders header and omits body fields", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: makeBlockResp()}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByHash", fmt.Sprintf(`[%q]`, hashHex))
		require.NoError(t, err)
		require.NotNil(t, s.byHash)
		assert.Equal(t, hashBytes, s.byHash.BlockHash)
		assert.False(t, s.byHash.IncludeTransactions)
		assert.Equal(t, chainID, s.byHash.GetChainId())
		assertHeaderOnly(t, result)
	})

	t.Run("eth_getHeaderByHash nil block renders null", func(t *testing.T) {
		s := &scriptedBdsServer{chainID: chainID, block: &evm.GetBlockResponse{}}
		client := newTestClient(t, startScriptedBdsServer(t, s))
		client.SetExpectedChainId(chainID)

		result, err := bdsCall(t, client, "eth_getHeaderByHash", fmt.Sprintf(`[%q]`, hashHex))
		require.NoError(t, err)
		assert.Equal(t, "null", string(result))
	})

	t.Run("invalid params never reach server", func(t *testing.T) {
		for _, tc := range []struct {
			method, params string
		}{
			{"eth_getHeaderByNumber", `[]`},
			{"eth_getHeaderByHash", `[]`},
			{"eth_getHeaderByHash", `["not-a-hash"]`},
		} {
			s := &scriptedBdsServer{chainID: chainID}
			client := newTestClient(t, startScriptedBdsServer(t, s))
			client.SetExpectedChainId(chainID)

			_, err := bdsCall(t, client, tc.method, tc.params)
			require.Error(t, err)
			assert.Equal(t, int64(0), s.calls.Load())
		}
	})
}
