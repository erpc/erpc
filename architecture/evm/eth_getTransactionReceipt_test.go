package evm

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTxHashParam(t *testing.T) {
	const hash = "0xe39263b2b8ccf8f18f344e860bb8eb62c68f6ee0de8c877131bc469e31af837e"
	ctx := context.Background()
	req := func(params string) *common.NormalizedRequest {
		return common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":` + params + `}`))
	}
	assert.Equal(t, hash, txHashParam(ctx, req(`["`+hash+`"]`)))
	assert.Equal(t, "", txHashParam(ctx, req(`[]`)))
	assert.Equal(t, "", txHashParam(ctx, req(`["0x1234"]`)))
	assert.Equal(t, "", txHashParam(ctx, req(`[42]`)))
	assert.Equal(t, "", txHashParam(ctx, req(`["`+hash[:65]+`g"]`)))
	assert.Equal(t, "", txHashParam(ctx, req(`["\"],\"x\":[\"`+strings.Repeat("a", 54)+`"]`)), "not a hash")
	assert.Equal(t, "", txHashParam(ctx, nil))
}

const probeTestHash = "0xe39263b2b8ccf8f18f344e860bb8eb62c68f6ee0de8c877131bc469e31af837e"

// receiptProbeFixture is a network with evm.probeNullReceipts on whose
// eth_getTransactionByHash lookups are answered by lookup, and one request
// with a null receipt to run the hook on.
type receiptProbeFixture struct {
	net     *queryTestNetwork
	ups     *queryTestConfigUpstream
	req     *common.NormalizedRequest
	lookups atomic.Int32
}

func newReceiptProbeFixture(lookup func(ctx context.Context, call int32) (string, error)) *receiptProbeFixture {
	f := &receiptProbeFixture{
		ups: &queryTestConfigUpstream{cfg: &common.UpstreamConfig{Id: "u1"}},
		req: common.NewNormalizedRequest([]byte(
			`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["` + probeTestHash + `"]}`)),
	}
	// Parsed before any hook runs, as a request is by the time it is routed.
	_, _ = f.req.JsonRpcRequest()
	on := true
	f.net = &queryTestNetwork{
		cfg: &common.NetworkConfig{Evm: &common.EvmNetworkConfig{ProbeNullReceipts: &on}},
		forwardFn: func(ctx context.Context, req *common.NormalizedRequest) (*common.NormalizedResponse, error) {
			result, err := lookup(ctx, f.lookups.Add(1))
			if err != nil {
				return nil, err
			}
			return common.NewNormalizedResponse().WithRequest(req).WithJsonRpcResponse(
				common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(result), nil)), nil
		},
	}
	return f
}

// hook runs the post-forward hook on a fresh null receipt and reports whether
// it became missing data.
func (f *receiptProbeFixture) hook(ctx context.Context) bool {
	rs := common.NewNormalizedResponse().WithRequest(f.req).WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(`null`), nil))
	_, err := upstreamPostForward_eth_getTransactionReceipt(ctx, f.net, f.ups, f.req, rs, nil)
	return common.HasErrorCode(err, common.ErrCodeEndpointMissingData)
}

func TestNullReceiptProbe(t *testing.T) {
	const mined = `{"hash":"` + probeTestHash + `","blockNumber":"0x10"}`
	const pending = `{"hash":"` + probeTestHash + `","blockNumber":null}`
	const another = `{"hash":"0x0000000000000000000000000000000000000000000000000000000000000001","blockNumber":"0x10"}`
	ctx := context.Background()

	t.Run("ConclusiveAnswersAreKeptForTheRequest", func(t *testing.T) {
		for _, tc := range []struct {
			name, tx string
			escalate bool
		}{
			{"Mined", mined, true},
			{"Pending", pending, false},
			{"Unknown", `null`, false},
		} {
			f := newReceiptProbeFixture(func(context.Context, int32) (string, error) { return tc.tx, nil })
			for i := 0; i < 3; i++ {
				assert.Equal(t, tc.escalate, f.hook(ctx), "%s, null receipt %d", tc.name, i)
			}
			assert.EqualValues(t, 1, f.lookups.Load(), "%s: one lookup for the request", tc.name)
		}
	})

	t.Run("InconclusiveLookupKeepsThisNullAndIsAskedAgain", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			first func() (string, error)
		}{
			{"Error", func() (string, error) { return "", errors.New("upstreams exhausted") }},
			{"AnotherTransaction", func() (string, error) { return another, nil }},
		} {
			f := newReceiptProbeFixture(func(_ context.Context, call int32) (string, error) {
				if call == 1 {
					return tc.first()
				}
				return mined, nil
			})
			assert.False(t, f.hook(ctx), "%s: the null this lookup was for stays the answer", tc.name)
			assert.True(t, f.hook(ctx), "%s: the next null receipt of the request escalates", tc.name)
			assert.True(t, f.hook(ctx), tc.name)
			assert.EqualValues(t, 2, f.lookups.Load(), "%s: asked again once, then kept", tc.name)
		}
	})

	t.Run("LookupOutlivesTheAttemptThatStartedIt", func(t *testing.T) {
		release := make(chan struct{})
		var lookupCtxErr atomic.Value
		f := newReceiptProbeFixture(func(c context.Context, _ int32) (string, error) {
			<-release
			if err := c.Err(); err != nil {
				lookupCtxErr.Store(err)
			}
			return mined, nil
		})
		// The attempt that sees the first null is cancelled (a hedge sibling
		// won, or its deadline passed) while the lookup is still out.
		legCtx, cancelLeg := context.WithCancel(ctx)
		done := make(chan bool, 1)
		go func() { done <- f.hook(legCtx) }()
		require.Eventually(t, func() bool { return f.lookups.Load() == 1 }, time.Second, time.Millisecond)
		cancelLeg()
		select {
		case escalated := <-done:
			assert.False(t, escalated, "a cancelled attempt is not held by the lookup")
		case <-time.After(time.Second):
			t.Fatal("the cancelled attempt waited for the lookup")
		}
		close(release)
		require.Eventually(t, func() bool { return f.hook(ctx) }, time.Second, time.Millisecond,
			"the lookup's answer is kept for the attempts that follow")
		assert.Nil(t, lookupCtxErr.Load(), "the attempt's cancellation does not reach the lookup")
		assert.EqualValues(t, 1, f.lookups.Load())
	})

	t.Run("ConcurrentNullReceiptsShareOneLookup", func(t *testing.T) {
		release := make(chan struct{})
		f := newReceiptProbeFixture(func(context.Context, int32) (string, error) {
			<-release
			return mined, nil
		})
		const legs = 8
		results := make(chan bool, legs)
		for i := 0; i < legs; i++ {
			go func() { results <- f.hook(ctx) }()
		}
		require.Eventually(t, func() bool { return f.lookups.Load() == 1 }, time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond) // let the other legs reach the wait
		close(release)
		for i := 0; i < legs; i++ {
			assert.True(t, <-results)
		}
		assert.EqualValues(t, 1, f.lookups.Load())
	})

	t.Run("NotAskedWhereItCannotChangeTheOutcome", func(t *testing.T) {
		off := false
		for _, tc := range []struct {
			name  string
			setup func(f *receiptProbeFixture) context.Context
		}{
			{"ProbeOff", func(f *receiptProbeFixture) context.Context { f.net.cfg.Evm.ProbeNullReceipts = nil; return ctx }},
			{"NoFailover", func(f *receiptProbeFixture) context.Context {
				f.net.cfg.Failover = &common.FailoverConfig{OnDefaultsExhausted: &off}
				return ctx
			}},
			{"ConsensusSlot", func(f *receiptProbeFixture) context.Context { return common.WithConsensusSlot(ctx) }},
			{"NoHash", func(f *receiptProbeFixture) context.Context {
				f.req = common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x12"]}`))
				return ctx
			}},
		} {
			f := newReceiptProbeFixture(func(context.Context, int32) (string, error) { return mined, nil })
			assert.False(t, f.hook(tc.setup(f)), tc.name)
			assert.EqualValues(t, 0, f.lookups.Load(), tc.name)
		}
	})
}
