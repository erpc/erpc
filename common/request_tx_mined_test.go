package common

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNormalizedRequest_ResolveTxMined(t *testing.T) {
	ctx := context.Background()
	newReq := func() *NormalizedRequest {
		return NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["0x1"]}`))
	}

	t.Run("NilRequestOrLookupIsNotMined", func(t *testing.T) {
		var nilReq *NormalizedRequest
		assert.False(t, nilReq.ResolveTxMined(ctx, func() (bool, bool) { return true, true }))
		assert.False(t, newReq().ResolveTxMined(ctx, nil))
	})

	t.Run("ConclusiveAnswerIsKept", func(t *testing.T) {
		for _, mined := range []bool{true, false} {
			var lookups atomic.Int32
			r := newReq()
			for i := 0; i < 3; i++ {
				assert.Equal(t, mined, r.ResolveTxMined(ctx, func() (bool, bool) { lookups.Add(1); return mined, true }))
			}
			assert.EqualValues(t, 1, lookups.Load())
		}
	})

	t.Run("InconclusiveAnswerIsNotKept", func(t *testing.T) {
		var lookups atomic.Int32
		r := newReq()
		// mined without conclusive is still no answer
		assert.False(t, r.ResolveTxMined(ctx, func() (bool, bool) { lookups.Add(1); return true, false }))
		assert.True(t, r.ResolveTxMined(ctx, func() (bool, bool) { lookups.Add(1); return true, true }))
		assert.EqualValues(t, 2, lookups.Load())
	})

	t.Run("CallerStopsWaitingWhenItsContextEnds", func(t *testing.T) {
		release := make(chan struct{})
		r := newReq()
		cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		start := time.Now()
		assert.False(t, r.ResolveTxMined(cctx, func() (bool, bool) { <-release; return true, true }))
		assert.Less(t, time.Since(start), time.Second)
		close(release)
		assert.Eventually(t, func() bool {
			return r.ResolveTxMined(ctx, func() (bool, bool) { return false, false })
		}, time.Second, time.Millisecond, "the lookup still records its answer")
	})
}
