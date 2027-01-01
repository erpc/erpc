package common

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEvmWireBlockTag(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name     string
		body     string
		wireOver []interface{}
		want     string
	}{
		{
			name: "safe tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["safe",false]}`,
			want: "safe",
		},
		{
			name: "uppercase pending tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["PENDING",false]}`,
			want: "pending",
		},
		{
			name: "finalized tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["finalized",false]}`,
			want: "finalized",
		},
		{
			name: "latest tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`,
			want: "latest",
		},
		{
			name: "earliest tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["earliest",false]}`,
			want: "earliest",
		},
		{
			name: "hex block number",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`,
			want: "",
		},
		{
			name: "zero hex block number",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x0",false]}`,
			want: "",
		},
		{
			name:     "interpolated hex overridden with latest wire param",
			body:     `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["0x10",false]}`,
			wireOver: []interface{}{"latest", false},
			want:     "latest",
		},
		{
			name:     "latest overridden with hex wire param",
			body:     `{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`,
			wireOver: []interface{}{"0x10", false},
			want:     "",
		},
		{
			name: "eip-1898 object with blockNumber tag",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":[{"to":"0x0000000000000000000000000000000000000001"},{"blockNumber":"safe"}]}`,
			want: "safe",
		},
		{
			name: "getLogs concrete fromBlock with safe toBlock",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"safe"}]}`,
			want: "safe",
		},
		{
			name: "getLogs mixed distinct tags returns empty",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"safe","toBlock":"latest"}]}`,
			want: "",
		},
		{
			name: "getLogs concrete range returns empty",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x10"}]}`,
			want: "",
		},
		{
			name: "realtime method without block selector",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`,
			want: "",
		},
		{
			name: "static finalized method",
			body: `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := NewNormalizedRequest([]byte(tc.body))
			c := ctx
			if tc.wireOver != nil {
				c = WithWireParams(ctx, req, tc.wireOver)
			}
			assert.Equal(t, tc.want, EvmWireBlockTag(c, req))
		})
	}
}

func TestIsServerUnsupportedError(t *testing.T) {
	serverRpc := NewErrEndpointUnsupported(NewErrJsonRpcExceptionInternal(
		-32601,
		JsonRpcErrorUnsupportedException,
		"block tag 'safe' not supported",
		nil,
		nil,
	))
	assert.True(t, IsServerUnsupportedError(serverRpc))

	grpcUnimpl := ExtractGrpcErrorFromGrpcStatus(status.New(codes.Unimplemented, "block tag 'safe' not supported"), nil)
	assert.True(t, IsServerUnsupportedError(grpcUnimpl))

	localUnmappable := NewErrEndpointUnsupported(errors.New("eth_getBalance: invalid address"))
	assert.False(t, IsServerUnsupportedError(localUnmappable))

	missingData := NewErrEndpointMissingData(NewErrJsonRpcExceptionInternal(
		-32014,
		JsonRpcErrorMissingData,
		"missing",
		nil,
		nil,
	), nil)
	assert.False(t, IsServerUnsupportedError(missingData))
	assert.False(t, IsServerUnsupportedError(nil))
}
