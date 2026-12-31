package data

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrpcConnector_HeaderMethods(t *testing.T) {
	const headerJSON = `{"number":"0x2a","hash":"0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","parentHash":"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "eth_getHeaderByNumber",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByNumber","params":["0x2a"]}`,
		},
		{
			name: "eth_getHeaderByHash",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getHeaderByHash","params":["0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`,
		},
	} {
		t.Run(tc.name+" hit", func(t *testing.T) {
			cli := &fakeBlockNumberClient{resp: blockResponse(t, headerJSON)}
			g := newBlockNumberConnector(t, cli)
			req := common.NewNormalizedRequest([]byte(tc.body))
			req.SetNetwork(fakeBlockNumberNetwork{})

			out, err := g.Get(context.Background(), "idx", "pk", "rk", req)
			require.NoError(t, err)
			assert.Equal(t, headerJSON, string(out))
		})

		t.Run(tc.name+" missing data maps to record not found", func(t *testing.T) {
			cli := &fakeBlockNumberClient{err: common.NewErrEndpointMissingData(assert.AnError, nil)}
			g := newBlockNumberConnector(t, cli)
			req := common.NewNormalizedRequest([]byte(tc.body))
			req.SetNetwork(fakeBlockNumberNetwork{})

			out, err := g.Get(context.Background(), "idx", "pk", "rk", req)
			assert.Nil(t, out)
			assert.True(t, common.HasErrorCode(err, common.ErrCodeRecordNotFound))
		})
	}
}
