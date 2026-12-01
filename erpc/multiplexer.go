package erpc

import (
	"context"
	"fmt"
	"sync"

	"github.com/erpc/erpc/common"
	"go.opentelemetry.io/otel/attribute"
)

type Multiplexer struct {
	hash string
	resp *common.NormalizedResponse
	err  error
	done chan struct{}
	once sync.Once

	// mu protects all mutable state: resp, err, closed, followers, and copyWg coordination.
	// RWMutex allows multiple followers to read resp concurrently.
	mu sync.RWMutex
	// copyWg tracks followers that are actively copying the response.
	// Cleanup waits for all followers to finish copying before releasing resources.
	copyWg sync.WaitGroup
	// followers counts followers registered via handleMultiplexing.
	followers int
	// closed is set when cleanup starts (or when Close sees zero followers);
	// prevents new followers from registering.
	closed bool
	// onCloseZeroFollowers detaches this multiplexer from the network's
	// inFlightRequests map when Close observes zero registered followers,
	// allowing Close to skip cloning resp.
	onCloseZeroFollowers func()
}

func NewMultiplexer(hash string) *Multiplexer {
	return &Multiplexer{
		hash: hash,
		done: make(chan struct{}),
	}
}

func (m *Multiplexer) Close(ctx context.Context, resp *common.NormalizedResponse, err error) {
	_, span := common.StartDetailSpan(ctx, "Multiplexer.Close")
	defer span.End()
	span.SetAttributes(attribute.String("multiplexer.hash", m.hash))

	// Ensure we only close once using once.Do for thread safety
	m.once.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()

		// Guarantee the done channel is closed even if cloning panics,
		// so followers never hang indefinitely.
		defer close(m.done)
		defer func() {
			if rec := recover(); rec != nil {
				m.resp = nil
				m.err = fmt.Errorf("panic in multiplexer close: %v", rec)
			}
		}()

		if m.followers == 0 && m.onCloseZeroFollowers != nil {
			// No follower registered: mark closed and detach from inFlightRequests
			// under lock so no latecomer can attach, then skip cloning resp.
			// On large responses (e.g. 200 MB eth_getLogs) this avoids an entire
			// redundant deep copy that cleanupMultiplexer would immediately discard.
			m.closed = true
			m.onCloseZeroFollowers()
			m.err = err
			return
		}

		if resp != nil {
			jrr, parseErr := resp.JsonRpcResponse(ctx)
			if parseErr != nil {
				if err == nil {
					err = parseErr
				}
				resp = nil
			} else if jrr == nil {
				resp = nil
			} else {
				cloned, cerr := jrr.Clone()
				if cerr != nil {
					resp = nil
					err = cerr
				} else {
					multiplexerResp := common.NewNormalizedResponse()
					multiplexerResp.WithSourceOf(resp)
					multiplexerResp.SetAttempts(resp.Attempts())
					multiplexerResp.SetRetries(resp.Retries())
					multiplexerResp.SetHedges(resp.Hedges())
					multiplexerResp.SetEvmBlockRef(resp.EvmBlockRef())
					multiplexerResp.SetEvmBlockNumber(resp.EvmBlockNumber())
					multiplexerResp.WithJsonRpcResponse(cloned)
					resp = multiplexerResp
				}
			}
		}

		m.resp = resp
		m.err = err
	})
}
