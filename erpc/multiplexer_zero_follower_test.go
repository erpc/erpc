package erpc

import (
	"bytes"
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultiplexer_ZeroFollowersSkipsClone(t *testing.T) {
	ctx := context.Background()
	n := &Network{inFlightRequests: &sync.Map{}}

	const payloadSize = 4 * 1024 * 1024 // 4 MiB
	bigResult := bytes.Repeat([]byte("a"), payloadSize)
	bigResult[0] = '"'
	bigResult[len(bigResult)-1] = '"'

	jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), bigResult, nil)
	require.NoError(t, err)
	resp := common.NewNormalizedResponse().WithJsonRpcResponse(jrr)

	hash := "zero-follower-hash"
	mlx := NewMultiplexer(hash)
	n.inFlightRequests.Store(hash, mlx)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	n.closeMultiplexer(ctx, mlx, resp, nil)
	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("zero-follower Close allocated %d bytes for %d-byte response", allocated, payloadSize)
	assert.Less(t, allocated, uint64(256*1024), "Close with 0 followers must not clone the large response")

	// Multiplexer must already be closed and removed from inFlightRequests.
	mlx.mu.RLock()
	assert.True(t, mlx.closed)
	assert.Nil(t, mlx.resp)
	mlx.mu.RUnlock()
	_, stillPresent := n.inFlightRequests.Load(hash)
	assert.False(t, stillPresent)

	// cleanupMultiplexer must still be safe and not evict a newer leader.
	newer := NewMultiplexer(hash)
	n.inFlightRequests.Store(hash, newer)
	n.cleanupMultiplexer(mlx)
	got, ok := n.inFlightRequests.Load(hash)
	require.True(t, ok)
	assert.Same(t, newer, got, "cleanup of old multiplexer must not evict a newer leader")
}

func TestMultiplexer_WithFollowerClonesAndDelivers(t *testing.T) {
	ctx := context.Background()
	n := &Network{inFlightRequests: &sync.Map{}}

	jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), []byte(`"0xdeadbeef"`), nil)
	require.NoError(t, err)
	resp := common.NewNormalizedResponse().WithJsonRpcResponse(jrr)

	hash := "with-follower-hash"
	mlx := NewMultiplexer(hash)
	n.inFlightRequests.Store(hash, mlx)

	// Simulate one follower registering before Close.
	mlx.mu.Lock()
	mlx.followers++
	mlx.copyWg.Add(1)
	mlx.mu.Unlock()

	n.closeMultiplexer(ctx, mlx, resp, nil)

	mlx.mu.RLock()
	require.NotNil(t, mlx.resp)
	clonedJrr, perr := mlx.resp.JsonRpcResponse(ctx)
	mlx.mu.RUnlock()
	require.NoError(t, perr)
	assert.Equal(t, `"0xdeadbeef"`, clonedJrr.GetResultString())

	// Release follower and clean up.
	mlx.copyWg.Done()
	n.cleanupMultiplexer(mlx)
	_, stillPresent := n.inFlightRequests.Load(hash)
	assert.False(t, stillPresent)
}

func TestMultiplexer_CanceledFollowersSkipClone(t *testing.T) {
	ctx := context.Background()
	n := &Network{inFlightRequests: &sync.Map{}}

	const payloadSize = 4 * 1024 * 1024 // 4 MiB
	bigResult := bytes.Repeat([]byte("a"), payloadSize)
	bigResult[0] = '"'
	bigResult[len(bigResult)-1] = '"'

	jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), bigResult, nil)
	require.NoError(t, err)
	resp := common.NewNormalizedResponse().WithJsonRpcResponse(jrr)

	hash := "canceled-follower-hash"
	mlx := NewMultiplexer(hash)
	n.inFlightRequests.Store(hash, mlx)

	// Register a real follower and wait in waitForMultiplexResult, then cancel it.
	mlx.mu.Lock()
	mlx.followers++
	mlx.copyWg.Add(1)
	mlx.mu.Unlock()

	followerCtx, cancelFollower := context.WithCancel(ctx)
	followerReq := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":2,"method":"eth_getLogs","params":[{}]}`))
	done := make(chan error, 1)
	go func() {
		_, err := n.waitForMultiplexResult(followerCtx, mlx, followerReq, time.Now())
		done <- err
	}()
	cancelFollower()
	require.ErrorIs(t, <-done, context.Canceled)

	// With the only follower canceled before Close, closeMultiplexer must skip cloning.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	n.closeMultiplexer(ctx, mlx, resp, nil)
	runtime.ReadMemStats(&after)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("canceled-follower Close allocated %d bytes for %d-byte response", allocated, payloadSize)
	assert.Less(t, allocated, uint64(256*1024), "Close after all followers canceled must skip cloning")
	mlx.mu.RLock()
	assert.True(t, mlx.closed)
	assert.Nil(t, mlx.resp)
	mlx.mu.RUnlock()
	n.cleanupMultiplexer(mlx)
}

func TestMultiplexer_ConcurrentZeroFollowerRace(t *testing.T) {
	ctx := context.Background()
	n := &Network{inFlightRequests: &sync.Map{}}
	const hash = "race-hash"

	jrr, err := common.NewJsonRpcResponseFromBytes([]byte("1"), []byte(`"0x1"`), nil)
	require.NoError(t, err)
	resp := common.NewNormalizedResponse().WithJsonRpcResponse(jrr)

	// Hammer concurrent leader Close + follower attach + cleanup under -race.
	for range 200 {
		mlx := NewMultiplexer(hash)
		n.inFlightRequests.Store(hash, mlx)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			n.closeMultiplexer(ctx, mlx, resp, nil)
			n.cleanupMultiplexer(mlx)
		}()
		go func() {
			defer wg.Done()
			if v, ok := n.inFlightRequests.Load(hash); ok {
				inf := v.(*Multiplexer)
				inf.mu.Lock()
				if inf.closed {
					inf.mu.Unlock()
					return
				}
				inf.followers++
				inf.copyWg.Add(1)
				inf.mu.Unlock()

				<-inf.done
				inf.mu.RLock()
				assert.NotNil(t, inf.resp, "registered follower must always see a cloned response")
				inf.mu.RUnlock()
				inf.copyWg.Done()
			}
		}()
		wg.Wait()
	}
}
