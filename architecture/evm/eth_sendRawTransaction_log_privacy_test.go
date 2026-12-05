package evm

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A transaction hash links a customer to their transaction. The warn line for a
// lookup mismatch must not carry the sent or the returned hash.
func TestNetworkPostForward_HashMismatchWarnCarriesNoHash(t *testing.T) {
	prevLevel, prevLogger := zerolog.GlobalLevel(), log.Logger
	var buf bytes.Buffer
	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	log.Logger = zerolog.New(&buf).Level(zerolog.WarnLevel)
	defer func() { zerolog.SetGlobalLevel(prevLevel); log.Logger = prevLogger }()

	n := new(mockNetwork)
	n.On("Id").Return("evm:8453").Maybe()
	n.On("Config").Return(&common.NetworkConfig{Evm: &common.EvmNetworkConfig{}}).Maybe()
	wrongHash := "0x" + strings.Repeat("de", 32)
	n.On("Forward", mock.Anything, mock.MatchedBy(func(r *common.NormalizedRequest) bool {
		m, _ := r.Method()
		return m == "eth_getTransactionByHash"
	})).Return(
		common.NewNormalizedResponse().WithJsonRpcResponse(
			common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`{"hash":"`+wrongHash+`","blockNumber":"0x1"}`), nil),
		),
		nil,
	).Once()

	_, err := networkPostForward_eth_sendRawTransaction(context.Background(), n, makeSendRawTxRequest(t), nil, makeExhaustedError())
	require.Error(t, err)

	out := buf.String()
	require.Contains(t, out, "different tx hash", "the warn line must still be written")
	assert.NotContains(t, out, wrongHash)
	assert.NotContains(t, out, strings.TrimPrefix(sendRawTxFixtureHash, "0x"))
}
