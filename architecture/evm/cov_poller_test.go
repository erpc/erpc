package evm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/data"
	"github.com/erpc/erpc/health"
	"github.com/erpc/erpc/telemetry"
	promUtil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// covPollerHandler scripts one upstream answer per JSON-RPC call.
type covPollerHandler func(method string, params []interface{}) (*common.NormalizedResponse, error)

// covPollerUpstream is a scriptable common.EvmUpstream: Forward delegates to a
// swappable handler and counts calls per method; EvmGetChainId and Cordon are
// observable so the chain-identity gate can be asserted on the poll paths.
type covPollerUpstream struct {
	cfg    *common.UpstreamConfig
	logger zerolog.Logger

	mu           sync.Mutex
	handler      covPollerHandler
	calls        map[string]int
	chainId      string
	chainErr     error
	chainIdCalls int
	cordoned     bool
	cordonReason string
}

func (u *covPollerUpstream) setHandler(h covPollerHandler) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.handler = h
}

func (u *covPollerUpstream) callCount(method string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[method]
}

func (u *covPollerUpstream) isCordoned() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.cordoned
}

func (u *covPollerUpstream) getChainIdCalls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.chainIdCalls
}

func (u *covPollerUpstream) Id() string                     { return u.cfg.Id }
func (u *covPollerUpstream) VendorName() string             { return "covpoller" }
func (u *covPollerUpstream) NetworkId() string              { return "evm:123" }
func (u *covPollerUpstream) NetworkLabel() string           { return "evm:123" }
func (u *covPollerUpstream) Config() *common.UpstreamConfig { return u.cfg }
func (u *covPollerUpstream) Logger() *zerolog.Logger        { return &u.logger }
func (u *covPollerUpstream) Vendor() common.Vendor          { return nil }
func (u *covPollerUpstream) Tracker() common.HealthTracker  { return nil }
func (u *covPollerUpstream) IgnoreMethod(string)            {}
func (u *covPollerUpstream) Uncordon(_, _ string)           {}
func (u *covPollerUpstream) ShouldHandleMethod(string) (bool, error) {
	return true, nil
}
func (u *covPollerUpstream) Forward(_ context.Context, nq *common.NormalizedRequest, _, _ bool) (*common.NormalizedResponse, error) {
	jrq, err := nq.JsonRpcRequest()
	if err != nil {
		return nil, err
	}
	u.mu.Lock()
	u.calls[jrq.Method]++
	h := u.handler
	u.mu.Unlock()
	return h(jrq.Method, jrq.Params)
}
func (u *covPollerUpstream) Cordon(_, reason string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cordoned = true
	u.cordonReason = reason
}
func (u *covPollerUpstream) EvmGetChainId(context.Context) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.chainIdCalls++
	return u.chainId, u.chainErr
}
func (u *covPollerUpstream) EvmIsBlockFinalized(context.Context, int64, bool) (bool, error) {
	return false, nil
}
func (u *covPollerUpstream) EvmAssertBlockAvailability(context.Context, string, common.AvailbilityConfidence, bool, int64) (bool, error) {
	return true, nil
}
func (u *covPollerUpstream) EvmSyncingState() common.EvmSyncingState {
	return common.EvmSyncingStateUnknown
}
func (u *covPollerUpstream) EvmStatePoller() common.EvmStatePoller { return nil }
func (u *covPollerUpstream) EvmEffectiveLatestBlock() int64        { return 0 }
func (u *covPollerUpstream) EvmEffectiveFinalizedBlock() int64     { return 0 }
func (u *covPollerUpstream) EvmBlockAvailabilityBounds() (int64, int64) {
	return math.MinInt64, math.MaxInt64
}

var _ common.EvmUpstream = (*covPollerUpstream)(nil)

// covPollerNew builds a poller over a covPollerUpstream (chainId 123, eth_chainId
// answering "123") backed by an in-memory shared state registry. UpdateMaxWait
// is generous so the foreground TryUpdateIfStale always applies the scripted
// answer synchronously, even under -race.
func covPollerNew(t *testing.T, id string, h covPollerHandler) (*EvmStatePoller, *covPollerUpstream, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	logger := zerolog.Nop()
	up := &covPollerUpstream{
		cfg: &common.UpstreamConfig{
			Id:   id,
			Type: common.UpstreamTypeEvm,
			Evm:  &common.EvmUpstreamConfig{ChainId: 123},
		},
		logger:  logger,
		handler: h,
		calls:   map[string]int{},
		chainId: "123",
	}
	ssr, err := data.NewSharedStateRegistry(ctx, &logger, &common.SharedStateConfig{
		Connector: &common.ConnectorConfig{
			Driver: common.DriverMemory,
			Memory: &common.MemoryConnectorConfig{MaxItems: 100_000, MaxTotalSize: "1GB"},
		},
		UpdateMaxWait: common.Duration(10 * time.Second),
	})
	require.NoError(t, err)
	tracker := health.NewTracker(&logger, "test", 2*time.Second)
	return NewEvmStatePoller("test", ctx, &logger, up, tracker, ssr), up, ctx
}

// covPollerFastDebounce makes every poll past ~1ms eligible to fetch again.
func covPollerFastDebounce(p *EvmStatePoller) {
	p.stateMu.Lock()
	p.debounceInterval = time.Millisecond
	p.stateMu.Unlock()
}

func covPollerResult(result string) *common.NormalizedResponse {
	return common.NewNormalizedResponse().WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`1`), []byte(result), nil))
}

func covPollerRpcError(code int, msg string) *common.NormalizedResponse {
	return common.NewNormalizedResponse().WithJsonRpcResponse(
		common.MustNewJsonRpcResponseFromBytes([]byte(`1`), nil,
			[]byte(fmt.Sprintf(`{"code":%d,"message":%q}`, code, msg))))
}

func covPollerBlock(num int64) *common.NormalizedResponse {
	return covPollerResult(fmt.Sprintf(`{"number":"0x%x","hash":"0x%064x","parentHash":"0x%064x","timestamp":"0x%x"}`, num, num+1, num, 1_700_000_000+num))
}

// covPollerBlockTag returns the first param of eth_getBlockByNumber.
func covPollerBlockTag(params []interface{}) string {
	if len(params) == 0 {
		return ""
	}
	s, _ := params[0].(string)
	return s
}

// covPollerBlocks answers latest/finalized with fixed heights and eth_syncing false.
func covPollerBlocks(latest, finalized int64) covPollerHandler {
	return func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		switch method {
		case "eth_getBlockByNumber":
			switch covPollerBlockTag(params) {
			case "latest":
				return covPollerBlock(latest), nil
			case "finalized":
				return covPollerBlock(finalized), nil
			}
		case "eth_syncing":
			return covPollerResult(`false`), nil
		}
		return nil, common.NewErrEndpointUnsupported(errors.New("unexpected " + method))
	}
}

// covPollerHistory answers latest with `latest` and a numbered block with full
// data only from `earliest` upward (null below), like a pruned node.
func covPollerHistory(latest, earliest int64) covPollerHandler {
	return func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		if method != "eth_getBlockByNumber" {
			return nil, common.NewErrEndpointUnsupported(errors.New("unexpected " + method))
		}
		tag := covPollerBlockTag(params)
		if tag == "latest" {
			return covPollerBlock(latest), nil
		}
		n, err := common.HexToInt64(tag)
		if err != nil {
			return nil, err
		}
		if n < earliest {
			return covPollerResult(`null`), nil
		}
		return covPollerBlock(n), nil
	}
}

func covPollerUnsupportedErrors() map[string]error {
	cause := errors.New("the method eth_getBlockByNumber does not exist/is not available")
	return map[string]error{
		"EndpointUnsupported": common.NewErrEndpointUnsupported(cause),
		"UpstreamSkipped":     common.NewErrUpstreamRequestSkipped(cause, "u"),
		"MethodIgnored":       common.NewErrUpstreamMethodIgnored("eth_getBlockByNumber", "u"),
		"ClientSideException": common.NewErrEndpointClientSideException(cause),
		"EmptyResult(no err)": nil,
	}
}

// ---------------------------------------------------------------------------
// Latest block polling
// ---------------------------------------------------------------------------

func TestCovPoller_PollLatest_GivesUpAfterTenUnsupportedAnswers(t *testing.T) {
	for name, uerr := range covPollerUnsupportedErrors() {
		t.Run(name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-latest-unsup", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
				if uerr == nil {
					return covPollerResult(`null`), nil
				}
				return nil, uerr
			})
			covPollerFastDebounce(p)

			v, err := p.PollLatestBlockNumber(ctx)
			require.NoError(t, err, "unsupported answers are not surfaced as poll errors")
			assert.Zero(t, v)
			d := p.GetDiagnostics()
			assert.Equal(t, 1, d.LatestBlockFailureCount)
			assert.False(t, d.SkipLatestBlockCheck, "one failure must not give up yet")

			require.Eventually(t, func() bool {
				_, _ = p.PollLatestBlockNumber(ctx)
				return p.GetDiagnostics().SkipLatestBlockCheck
			}, 5*time.Second, 2*time.Millisecond)

			d = p.GetDiagnostics()
			assert.Equal(t, 10, d.LatestBlockFailureCount)
			assert.False(t, d.LatestBlockSuccessfulOnce)
			assert.Contains(t, d.LatestBlockDetectionIssue, "latest block check given up")

			calls := up.callCount("eth_getBlockByNumber")
			v, err = p.PollLatestBlockNumber(ctx)
			require.NoError(t, err)
			assert.Zero(t, v)
			assert.Equal(t, calls, up.callCount("eth_getBlockByNumber"), "after giving up the upstream is not asked again")
			assert.True(t, p.LatestUnsupported(), "no poll source while given up")

			// PollerGiveUpExpiry later it is retried once; a refused retry
			// gives it up again at once.
			covPollerExpireGiveUp(p, &p.latestGiveUp)
			assert.False(t, p.LatestUnsupported(), "the give-up expires")
			time.Sleep(20 * time.Millisecond) // past the poll debounce
			_, _ = p.PollLatestBlockNumber(ctx)
			assert.Equal(t, calls+1, up.callCount("eth_getBlockByNumber"), "an expired give-up is retried")
			assert.True(t, p.LatestUnsupported(), "a refused retry gives up again")
			time.Sleep(20 * time.Millisecond)
			_, _ = p.PollLatestBlockNumber(ctx)
			assert.Equal(t, calls+1, up.callCount("eth_getBlockByNumber"))
		})
	}

	// An upstream that starts without blocks answers missing data until it
	// holds one: no refusal, so its head is used once it has one.
	t.Run("EndpointMissingData", func(t *testing.T) {
		noBlock := common.NewErrEndpointMissingData(errors.New("requested data is not available yet"), nil)
		p, up, ctx := covPollerNew(t, "cov-latest-noblock", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, noBlock
		})
		covPollerFastDebounce(p)

		require.Eventually(t, func() bool {
			_, _ = p.PollLatestBlockNumber(ctx)
			return up.callCount("eth_getBlockByNumber") >= 2*giveUpRefusals
		}, 5*time.Second, 2*time.Millisecond, "an upstream without blocks is polled past the give-up count")
		d := p.GetDiagnostics()
		assert.False(t, d.SkipLatestBlockCheck)
		assert.Zero(t, d.LatestBlockFailureCount)
		assert.False(t, p.LatestUnsupported())

		up.setHandler(covPollerBlocks(100, 90))
		require.Eventually(t, func() bool {
			_, _ = p.PollLatestBlockNumber(ctx)
			return p.LatestBlock() == 100
		}, 5*time.Second, 2*time.Millisecond, "its head is used once it holds a block")
		assert.True(t, p.GetDiagnostics().LatestBlockSuccessfulOnce)
	})
}

func TestCovPoller_PollLatest_UnsupportedAfterSuccessNeverGivesUp(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-latest-after-success", covPollerBlocks(100, 90))
	covPollerFastDebounce(p)

	v, err := p.PollLatestBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(100), v)

	up.setHandler(func(string, []interface{}) (*common.NormalizedResponse, error) {
		return nil, common.NewErrEndpointUnsupported(errors.New("gone"))
	})
	require.Eventually(t, func() bool {
		_, _ = p.PollLatestBlockNumber(ctx)
		return up.callCount("eth_getBlockByNumber") >= 4
	}, 5*time.Second, 2*time.Millisecond)

	d := p.GetDiagnostics()
	assert.True(t, d.LatestBlockSuccessfulOnce)
	assert.Zero(t, d.LatestBlockFailureCount, "failures after a success do not count toward giving up")
	assert.False(t, d.SkipLatestBlockCheck)
	assert.Empty(t, d.LatestBlockDetectionIssue)
	assert.Equal(t, int64(100), p.LatestBlock(), "a failed poll keeps the last known head")
}

func TestCovPoller_PollLatest_TransientErrorsAreReturnedNotCounted(t *testing.T) {
	serverErr := common.NewErrEndpointServerSideException(errors.New("upstream 502"), nil, 502)
	p, _, ctx := covPollerNew(t, "cov-latest-transient", func(string, []interface{}) (*common.NormalizedResponse, error) {
		return nil, serverErr
	})

	_, err := p.PollLatestBlockNumber(ctx)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeEndpointServerSideException))
	d := p.GetDiagnostics()
	assert.Zero(t, d.LatestBlockFailureCount)
	assert.False(t, d.SkipLatestBlockCheck)
	// A server-side failure is already recorded by tryForward; the poller adds nothing.
	m := p.tracker.GetUpstreamMethodMetrics(p.upstream, "eth_getBlockByNumber", common.DataFinalityStateAll)
	assert.Zero(t, m.ErrorsTotal.Load())
}

func TestCovPoller_PollLatest_OpenCircuitBreakerIsRecordedOnTracker(t *testing.T) {
	cbErr := common.NewErrFailsafeCircuitBreakerOpen(common.ScopeUpstream, nil, nil)
	p, _, ctx := covPollerNew(t, "cov-latest-cb", func(string, []interface{}) (*common.NormalizedResponse, error) {
		return nil, cbErr
	})

	_, err := p.PollLatestBlockNumber(ctx)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen))

	m := p.tracker.GetUpstreamMethodMetrics(p.upstream, "eth_getBlockByNumber", common.DataFinalityStateAll)
	assert.Equal(t, int64(1), m.RequestsTotal.Load())
	assert.Equal(t, int64(1), m.ErrorsTotal.Load(), "short-circuited polls must still move the error rate")
}

func TestCovPoller_PollLatest_MalformedBlockAnswersAreErrors(t *testing.T) {
	cases := []struct {
		name   string
		resp   *common.NormalizedResponse
		expect string
	}{
		{"json-rpc error", covPollerRpcError(-32000, "header not found"), "header not found"},
		{"block without number", covPollerResult(`{"hash":"0xabc"}`), "cannot get block number from block data"},
		{"unparseable number", covPollerResult(`{"number":"0xzz"}`), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, ctx := covPollerNew(t, "cov-latest-malformed", func(string, []interface{}) (*common.NormalizedResponse, error) {
				return tc.resp, nil
			})
			v, err := p.PollLatestBlockNumber(ctx)
			require.Error(t, err)
			if tc.expect != "" {
				assert.Contains(t, err.Error(), tc.expect)
			}
			assert.Zero(t, v)
			assert.Zero(t, p.LatestBlock())
			assert.Zero(t, p.GetDiagnostics().LatestBlockFailureCount, "malformed answers are transient, not 'unsupported'")
		})
	}
}

// Intake check 0 parses a polled block once: an optional field that does
// not parse counts as absent, and the header still votes, before and after
// intake binds (spec §5.3). Timestamps read as main read them.
func TestCovPoller_PollLatest_OptionalFieldsThatDoNotParseCountAsAbsent(t *testing.T) {
	block := func(extra string) string {
		return fmt.Sprintf(`{"number":"0x64","hash":"0x%064x","parentHash":"0x%064x",%s}`, 101, 100, extra)
	}
	cases := []struct {
		name, extra string
		timestamp   int64
	}{
		{"json integer timestamp", `"timestamp":1700000100`, 1_700_000_100},
		{"decimal string timestamp", `"timestamp":"1700000100"`, 1_700_000_100},
		{"hex timestamp", `"timestamp":"0x6553f164"`, 0x6553f164},
		{"unparseable timestamp", `"timestamp":"0xzz"`, 0},
		{"fractional timestamp", `"timestamp":1.7e9`, 0},
		{"short logsBloom", `"timestamp":"0x6553f164","logsBloom":"0x12"`, 0x6553f164},
		{"numeric transactionsRoot", `"timestamp":"0x6553f164","transactionsRoot":7`, 0x6553f164},
		{"unparseable gasUsed", `"timestamp":"0x6553f164","gasUsed":"lots"`, 0x6553f164},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := block(tc.extra)
			handler := func(string, []interface{}) (*common.NormalizedResponse, error) {
				return covPollerResult(raw), nil
			}
			header := func(t *testing.T, a common.HeadAnswer) SourceHeader {
				t.Helper()
				require.NoError(t, a.Err)
				assert.Equal(t, common.AskFetched, a.Outcome)
				require.NotNil(t, a.Header, "the header passes check 0")
				sh := a.Header.(SourceHeader)
				assert.Equal(t, uint64(100), sh.Cursor().Number)
				assert.Equal(t, tc.timestamp, sh.Timestamp())
				assert.JSONEq(t, raw, string(sh.Raw()), "the header keeps its source bytes")
				return sh
			}

			// Before intake binds, the poll itself moves the counter.
			p, _, ctx := covPollerNew(t, "cov-latest-optional", handler)
			a := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
			header(t, a)
			assert.Equal(t, int64(100), a.Block)
			assert.Equal(t, int64(100), p.LatestBlock())

			bound, _, ctx := covPollerNew(t, "cov-latest-optional-bound", handler)
			in := &covPollerIntake{}
			bound.BindIntake(in)
			sh := header(t, bound.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal))
			in.mu.Lock()
			defer in.mu.Unlock()
			require.NoError(t, in.malformed, "intake takes the header as a vote")
			assert.Equal(t, sh.Cursor(), in.header.Cursor())
		})
	}
}

func TestCovPoller_PollLatest_IsMonotonicAndIgnoresSmallRollbacks(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-latest-monotonic", covPollerBlocks(100, 90))
	covPollerFastDebounce(p)

	v, err := p.PollLatestBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(100), v)

	up.setHandler(covPollerBlocks(95, 90)) // lagging backend, within rollback tolerance
	calls := up.callCount("eth_getBlockByNumber")
	require.Eventually(t, func() bool {
		_, _ = p.PollLatestBlockNumber(ctx)
		return up.callCount("eth_getBlockByNumber") > calls
	}, 5*time.Second, 2*time.Millisecond)
	assert.Equal(t, int64(100), p.LatestBlock(), "small rollback must be ignored")

	p.SuggestLatestBlock(50, time.Now())
	assert.Equal(t, int64(100), p.LatestBlock(), "lower suggestion must be ignored")

	up.setHandler(covPollerBlocks(120, 90))
	require.Eventually(t, func() bool {
		_, _ = p.PollLatestBlockNumber(ctx)
		return p.LatestBlock() == 120
	}, 5*time.Second, 2*time.Millisecond)
	assert.True(t, p.GetDiagnostics().LatestBlockSuccessfulOnce)
}

func TestCovPoller_PollLatest_MajorMoveChainIdGate(t *testing.T) {
	t.Run("forward jump from another chain is rejected and cordons", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-latest-gate-fwd", covPollerBlocks(5_000_000, 90))
		up.chainId = "999"
		p.latestBlockShared.TryUpdate(ctx, 1000, time.Now())

		// The seed made the counter fresh: a hash need still fetches.
		_, err := covPollerFetch(p, ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(1000), p.LatestBlock())
		assert.True(t, up.isCordoned())
		assert.Contains(t, up.cordonReason, "chain identity mismatch on major latest head move")
	})

	t.Run("large rollback from another chain is rejected and cordons", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-latest-gate-back", covPollerBlocks(1000, 90))
		up.chainId = "999"
		p.latestBlockShared.TryUpdate(ctx, 5_000_000, time.Now())

		_, err := covPollerFetch(p, ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(5_000_000), p.LatestBlock())
		assert.True(t, up.isCordoned(), "a major backward move is gated just like a forward one")
	})

	t.Run("verified major jump is accepted", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-latest-gate-ok", covPollerBlocks(5_000_000, 90))
		p.latestBlockShared.TryUpdate(ctx, 1000, time.Now())

		v, err := covPollerFetch(p, ctx)
		require.NoError(t, err)
		assert.Equal(t, int64(5_000_000), v)
		assert.Equal(t, 1, up.getChainIdCalls())
		assert.False(t, up.isCordoned())
	})

	t.Run("upstream without EvmGetChainId cannot be verified and passes", func(t *testing.T) {
		lg := zerolog.Nop()
		cu := &canaryUpstream{
			logger: lg,
			cfg: &common.UpstreamConfig{
				Id: "cov-latest-gate-plain", Type: common.UpstreamTypeEvm,
				Evm: &common.EvmUpstreamConfig{ChainId: 123},
			},
			handler: func(string, string) (*common.NormalizedResponse, error) { return nil, nil },
		}
		base, _, _ := covPollerNew(t, "cov-latest-gate-plain-base", covPollerBlocks(1, 1))
		p := NewEvmStatePoller("test", context.Background(), &lg, cu, base.tracker, base.sharedStateRegistry)
		assert.True(t, p.verifyChainIdOnMajorHeadMove(context.Background(), "latest", 1000, 5_000_000))
	})
}

// covPollerFetch is an Ask with a hash need, which fetches however fresh
// the counter is: the counter after it and its error.
func covPollerFetch(p *EvmStatePoller, ctx context.Context) (int64, error) {
	a := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
	return a.Block, a.Err
}

// ---------------------------------------------------------------------------
// Finalized block polling
// ---------------------------------------------------------------------------

func TestCovPoller_PollFinalized_GivesUpAfterTenUnsupportedAnswers(t *testing.T) {
	refusals := covPollerUnsupportedErrors()
	// A node without the finalized tag can answer it as missing data.
	refusals["EndpointMissingData"] = common.NewErrEndpointMissingData(errors.New("finalized block not found"), nil)
	for _, name := range []string{"EmptyResult(no err)", "ClientSideException", "EndpointUnsupported", "EndpointMissingData"} {
		uerr := refusals[name]
		t.Run(name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-fin-unsup", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
				if uerr == nil {
					return covPollerResult(`null`), nil
				}
				return nil, uerr
			})
			covPollerFastDebounce(p)
			// The upstream holds blocks: its finalized refusals count.
			p.latestBlockShared.TryUpdate(ctx, 1000, time.Now())

			v, err := p.PollFinalizedBlockNumber(ctx)
			require.NoError(t, err)
			assert.Zero(t, v)
			assert.Equal(t, 1, p.GetDiagnostics().FinalizedBlockFailureCount)

			require.Eventually(t, func() bool {
				_, _ = p.PollFinalizedBlockNumber(ctx)
				return p.GetDiagnostics().SkipFinalizedCheck
			}, 5*time.Second, 2*time.Millisecond)

			d := p.GetDiagnostics()
			assert.Equal(t, 10, d.FinalizedBlockFailureCount)
			assert.Contains(t, d.FinalizedBlockDetectionIssue, "finalized block check given up")

			calls := up.callCount("eth_getBlockByNumber")
			v, err = p.PollFinalizedBlockNumber(ctx)
			require.NoError(t, err)
			assert.Zero(t, v)
			assert.Equal(t, calls, up.callCount("eth_getBlockByNumber"))
			_, derived := p.DerivedFinalized()
			assert.True(t, derived, "a given-up finalized tag is derived from latest")

			// PollerGiveUpExpiry later it is retried once; finality stays
			// derived through the retry, and a refused retry gives up again.
			covPollerExpireGiveUp(p, &p.finalizedGiveUp)
			_, derived = p.DerivedFinalized()
			assert.True(t, derived, "derived finality never flips off on a retry")
			time.Sleep(20 * time.Millisecond) // past the poll debounce
			_, _ = p.PollFinalizedBlockNumber(ctx)
			assert.Equal(t, calls+1, up.callCount("eth_getBlockByNumber"), "an expired give-up is retried")
			time.Sleep(20 * time.Millisecond)
			_, _ = p.PollFinalizedBlockNumber(ctx)
			assert.Equal(t, calls+1, up.callCount("eth_getBlockByNumber"), "a refused retry gives up again")
		})
	}

	// Before any block, missing data says nothing about the tag: no refusal.
	t.Run("EndpointMissingData before any block", func(t *testing.T) {
		noBlock := common.NewErrEndpointMissingData(errors.New("requested data is not available yet"), nil)
		p, up, ctx := covPollerNew(t, "cov-fin-noblock", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, noBlock
		})
		covPollerFastDebounce(p)

		require.Eventually(t, func() bool {
			_, _ = p.PollFinalizedBlockNumber(ctx)
			return up.callCount("eth_getBlockByNumber") >= 2*giveUpRefusals
		}, 5*time.Second, 2*time.Millisecond, "an upstream without blocks is polled past the give-up count")
		assert.False(t, p.GetDiagnostics().SkipFinalizedCheck)
		_, derived := p.DerivedFinalized()
		assert.False(t, derived, "no finality is derived for an upstream without blocks")

		up.setHandler(covPollerBlocks(100, 90))
		require.Eventually(t, func() bool {
			_, _ = p.PollFinalizedBlockNumber(ctx)
			return p.FinalizedBlock() == 90
		}, 5*time.Second, 2*time.Millisecond, "its finalized tag is used once it holds a block")
	})
}

// covPollerExpireGiveUp backdates g's give-up by PollerGiveUpExpiry.
func covPollerExpireGiveUp(p *EvmStatePoller, g *giveUp) {
	p.stateMu.Lock()
	g.at = time.Now().Add(-PollerGiveUpExpiry.Load())
	p.stateMu.Unlock()
}

func TestCovPoller_PollFinalized_UnsupportedAfterSuccessNeverGivesUp(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-fin-after-success", covPollerBlocks(100, 90))
	covPollerFastDebounce(p)

	v, err := p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(90), v)

	up.setHandler(func(string, []interface{}) (*common.NormalizedResponse, error) {
		return covPollerResult(`null`), nil
	})
	require.Eventually(t, func() bool {
		_, _ = p.PollFinalizedBlockNumber(ctx)
		return up.callCount("eth_getBlockByNumber") >= 4
	}, 5*time.Second, 2*time.Millisecond)

	d := p.GetDiagnostics()
	assert.True(t, d.FinalizedBlockSuccessfulOnce)
	assert.Zero(t, d.FinalizedBlockFailureCount)
	assert.False(t, d.SkipFinalizedCheck)
	assert.Equal(t, int64(90), p.FinalizedBlock())
}

func TestCovPoller_PollFinalized_OpenCircuitBreakerIsRecordedOnTracker(t *testing.T) {
	cbErr := common.NewErrFailsafeCircuitBreakerOpen(common.ScopeUpstream, nil, nil)
	p, _, ctx := covPollerNew(t, "cov-fin-cb", func(string, []interface{}) (*common.NormalizedResponse, error) {
		return nil, cbErr
	})

	_, err := p.PollFinalizedBlockNumber(ctx)
	require.Error(t, err)
	assert.True(t, common.HasErrorCode(err, common.ErrCodeFailsafeCircuitBreakerOpen))
	m := p.tracker.GetUpstreamMethodMetrics(p.upstream, "eth_getBlockByNumber", common.DataFinalityStateAll)
	assert.Equal(t, int64(1), m.RequestsTotal.Load())
	assert.Equal(t, int64(1), m.ErrorsTotal.Load())
	assert.Zero(t, p.GetDiagnostics().FinalizedBlockFailureCount)
}

func TestCovPoller_PollFinalized_MajorJumpFromAnotherChainIsRejected(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-fin-gate", covPollerBlocks(5_000_100, 5_000_000))
	up.chainId = "999"
	covPollerFastDebounce(p)
	p.finalizedBlockShared.TryUpdate(ctx, 1000, time.Now()) // marks the shared value fresh

	require.Eventually(t, func() bool {
		v, err := p.PollFinalizedBlockNumber(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1000), v)
		return up.isCordoned()
	}, 5*time.Second, 2*time.Millisecond)
	assert.Equal(t, int64(1000), p.FinalizedBlock())
	assert.Contains(t, up.cordonReason, "major finalized head move")
}

// ---------------------------------------------------------------------------
// Debounce resolution
// ---------------------------------------------------------------------------

func TestCovPoller_ResolveDebounce_DynamicMultiplierScalesBlockTime(t *testing.T) {
	p, up, _ := covPollerNew(t, "cov-debounce-mult", covPollerBlocks(1, 1))
	feedBlockTime(t, p, up, 1, 12) // 12s blocks

	half := 0.5
	bt := p.tracker.GetNetworkBlockTime(up.NetworkId())
	assert.Equal(t, time.Duration(float64(bt)*half), p.resolveDebounce(&common.EvmNetworkConfig{DynamicBlockTimeDebounceMultiplier: &half}))

	zero := 0.0
	assert.Equal(t, time.Duration(float64(bt)*common.DefaultDynamicBlockTimeDebounceMultiplier),
		p.resolveDebounce(&common.EvmNetworkConfig{DynamicBlockTimeDebounceMultiplier: &zero}),
		"a non-positive multiplier falls back to the default")
}

func TestCovPoller_ResolveFinalizedDebounce(t *testing.T) {
	const base = 2 * time.Second
	half := 0.5
	zero := 0.0

	newPoller := func(t *testing.T) (*EvmStatePoller, *covPollerUpstream, context.Context) {
		p, up, ctx := covPollerNew(t, "cov-fin-debounce", covPollerBlocks(1, 1))
		feedBlockTime(t, p, up, 1, 12)
		p.finalizedBlockShared.TryUpdate(ctx, 1_000_000, time.Now())
		p.latestBlockShared.TryUpdate(ctx, 1_000_100, time.Now())
		return p, up, ctx
	}

	t.Run("widened to a fraction of the finality window", func(t *testing.T) {
		p, _, _ := newPoller(t)
		got := p.resolveFinalizedDebounce(&common.EvmNetworkConfig{FinalizedDebounceDepthMultiplier: &half}, base)
		bt := p.tracker.GetNetworkBlockTime(p.upstream.NetworkId())
		require.Greater(t, time.Duration(float64(100)*float64(bt)*half), base)
		assert.Equal(t, time.Duration(float64(100)*float64(bt)*half), got)
	})

	t.Run("never narrower than the regular debounce", func(t *testing.T) {
		p, _, _ := newPoller(t)
		got := p.resolveFinalizedDebounce(&common.EvmNetworkConfig{FinalizedDebounceDepthMultiplier: &half}, time.Hour)
		assert.Equal(t, time.Hour, got)
	})

	t.Run("non-positive multiplier keeps the regular debounce", func(t *testing.T) {
		p, _, _ := newPoller(t)
		assert.Equal(t, base, p.resolveFinalizedDebounce(&common.EvmNetworkConfig{FinalizedDebounceDepthMultiplier: &zero}, base))
	})

	t.Run("unset multiplier keeps the regular debounce", func(t *testing.T) {
		p, _, _ := newPoller(t)
		assert.Equal(t, base, p.resolveFinalizedDebounce(&common.EvmNetworkConfig{}, base))
		assert.Equal(t, base, p.resolveFinalizedDebounce(nil, base))
	})

	t.Run("upstream behind the network finalized keeps the regular debounce", func(t *testing.T) {
		p, up, _ := newPoller(t)
		// The tracker learns of a higher finalized block than this poller holds.
		p.tracker.SetFinalizedBlockNumber(up, 1_000_050)
		require.Equal(t, int64(1_000_050), p.tracker.GetNetworkFinalizedBlock(up.NetworkId()))
		assert.Equal(t, base, p.resolveFinalizedDebounce(&common.EvmNetworkConfig{FinalizedDebounceDepthMultiplier: &half}, base))
	})
}

func TestCovPoller_FinalizedPollerDebounce(t *testing.T) {
	var finCalls atomic.Int32
	var finVal atomic.Int64
	finVal.Store(100)
	h := func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		if method == "eth_getBlockByNumber" && len(params) > 0 && params[0] == "finalized" {
			finCalls.Add(1)
			return covPollerResult(fmt.Sprintf(`{"number":"0x%x","timestamp":"0x67000000"}`, finVal.Load())), nil
		}
		return covPollerBlocks(1000, finVal.Load())(method, params)
	}
	p, up, ctx := covPollerNew(t, "cov-fin-explicit-debounce", h)
	covPollerFastDebounce(p)
	up.cfg.Evm.FinalizedPollerDebounce = common.Duration(500 * time.Millisecond)

	// Cold start: first poll fetches immediately.
	v, err := p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(100), v)
	assert.Equal(t, int32(1), finCalls.Load())

	// While the finality delay is unknown the debounce holds nothing back.
	finVal.Store(110)
	time.Sleep(5 * time.Millisecond)
	assert.True(t, p.RefreshFinalized(ctx, time.Millisecond), "no head yet: no floor")
	assert.Equal(t, int64(110), p.FinalizedBlock())
	assert.Equal(t, int32(2), finCalls.Load())

	// Finality far behind the head: periodic and demand-driven refreshes skip
	// fetching within finalizedPollerDebounce, a newer finalized block or not.
	feedBlockTime(t, p, up, 1, 12)
	finVal.Store(120)
	time.Sleep(5 * time.Millisecond)

	v, err = p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(110), v)
	assert.Equal(t, int32(2), finCalls.Load(), "periodic finalized poll debounced")

	assert.False(t, p.RefreshFinalized(ctx, 0), "RefreshFinalized(0) skips within finalizedPollerDebounce")
	assert.False(t, p.RefreshFinalized(ctx, time.Millisecond), "RefreshFinalized(1ms) skips within finalizedPollerDebounce")
	assert.Equal(t, int32(2), finCalls.Load())

	// Once finalizedPollerDebounce elapses, RefreshFinalized fetches again.
	time.Sleep(550 * time.Millisecond)
	assert.True(t, p.RefreshFinalized(ctx, time.Millisecond))
	assert.Equal(t, int32(3), finCalls.Load())
	assert.Equal(t, int64(120), p.FinalizedBlock())
}

// A debounce longer than the chain's own finality delay yields to that delay on
// every poll path, so a fast-finality chain never serves a block as old as the
// debounce.
func TestCovPoller_FinalizedPollerDebounce_YieldsToFastFinality(t *testing.T) {
	var finVal atomic.Int64
	h := func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		return covPollerBlocks(1_000_800, finVal.Load())(method, params)
	}
	p, up, ctx := covPollerNew(t, "cov-fin-fast-finality", h)
	covPollerFastDebounce(p)
	up.cfg.Evm.FinalizedPollerDebounce = common.Duration(5 * time.Minute)
	feedBlockTime(t, p, up, 100, 1) // 10ms blocks, head 1_000_800

	// Finality 90 blocks (900ms) deep: polls are at most 300ms apart.
	finVal.Store(1_000_710)
	_, err := p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.InDelta(t, 300*time.Millisecond, p.finalizedPollFloor(), float64(time.Millisecond))

	finVal.Store(1_000_740)
	assert.False(t, p.RefreshFinalized(ctx, time.Millisecond), "the floor still spaces polls")
	time.Sleep(320 * time.Millisecond)
	assert.True(t, p.RefreshFinalized(ctx, time.Millisecond), "demand refresh")
	assert.Equal(t, int64(1_000_740), p.FinalizedBlock())

	finVal.Store(1_000_770)
	time.Sleep(320 * time.Millisecond)
	v, err := p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1_000_770), v, "periodic poll")
}

// Covers the boundary case where finalizedPollerDebounce equals statePollerInterval
// and the next periodic tick arrives inside the debounce window after the recorded
// attempt timestamp and skips: health.Tracker must keep FinalizationLag at 0 strictly
// beyond the old 1x-interval deadline until d + statePollerInterval elapses.
func TestCovPoller_FinalizedPollerDebounce_SkippedBoundaryTickKeepsLagCredit(t *testing.T) {
	var finCalls atomic.Int32
	var finVal atomic.Int64
	finVal.Store(100)
	const tickInterval = 30 * time.Second

	h := func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		if method == "eth_getBlockByNumber" && len(params) > 0 && params[0] == "finalized" {
			finCalls.Add(1)
			return covPollerResult(fmt.Sprintf(`{"number":"0x%x","timestamp":"0x67000000"}`, finVal.Load())), nil
		}
		return covPollerBlocks(1000, finVal.Load())(method, params)
	}
	p, up, ctx := covPollerNew(t, "cov-fin-boundary-tick", h)
	covPollerFastDebounce(p)
	up.cfg.Evm.StatePollerInterval = common.Duration(tickInterval)
	up.cfg.Evm.FinalizedPollerDebounce = common.Duration(tickInterval)

	// Drive the tracker clock explicitly so the assertions are independent of
	// OS scheduler timing and strictly beyond the old 30s deadline.
	start := time.Unix(1700000000, 0)
	var elapsed time.Duration
	p.tracker.SetClockForTest(func() time.Time { return start.Add(elapsed) })
	// Finality far behind the head, so the whole debounce applies.
	feedBlockTime(t, p, up, 1, 12)

	// Two peer reporters advance the corroborated network finalized block.
	peerA := common.NewFakeUpstream("peer-a")
	peerB := common.NewFakeUpstream("peer-b")
	p.tracker.SetFinalizedBlockNumber(peerA, 100)
	p.tracker.SetFinalizedBlockNumber(peerB, 100)

	// Initial poll records a real attempt/report timestamp on finalizedBlockShared
	// and reports finalized 100 to the tracker at elapsed=0.
	v, err := p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(100), v)
	assert.Equal(t, int32(1), finCalls.Load())

	// Next periodic tick arrives inside the 30s debounce window after completion
	// and deterministically skips without fetching the new finalized block 120.
	finVal.Store(120)
	v, err = p.PollFinalizedBlockNumber(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(100), v, "periodic tick inside finalizedPollerDebounce must skip")
	assert.Equal(t, int32(1), finCalls.Load())

	// Advance tracker clock strictly past the old 30s credit deadline (45s > 30s),
	// still inside finalizedPollerDebounce + statePollerInterval (60s): lag stays 0.
	elapsed = 45 * time.Second
	p.tracker.SetFinalizedBlockNumber(peerA, 120)
	p.tracker.SetFinalizedBlockNumber(peerB, 120)
	assert.Equal(t, int64(0),
		p.tracker.GetUpstreamMethodMetrics(up, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
		"healthy upstream keeps zero finalization lag past 30s while waiting for the +60s tick")

	// Past d + interval (65s > 60s), missing reports accrue honest finalization lag.
	elapsed = 65 * time.Second
	p.tracker.SetFinalizedBlockNumber(peerA, 150)
	p.tracker.SetFinalizedBlockNumber(peerB, 150)
	assert.Equal(t, int64(30),
		p.tracker.GetUpstreamMethodMetrics(up, "*", common.DataFinalityStateAll).FinalizationLag.Load(),
		"past finalizedPollerDebounce + statePollerInterval, missing reports count as lag")
}

// ---------------------------------------------------------------------------
// Suggest / refresh / callbacks
// ---------------------------------------------------------------------------

func TestCovPoller_SuggestLatestBlock_MajorJumpWhileVerificationInFlightIsDropped(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-suggest-inflight", covPollerBlocks(1, 1))
	p.latestBlockShared.TryUpdate(ctx, 1000, time.Now())

	p.latestMajorVerifyInProgress.Lock()
	p.SuggestLatestBlock(5_000_000, time.Now())
	// The busy path returns synchronously without spawning any verification.
	assert.Equal(t, int64(1000), p.LatestBlock())
	assert.Zero(t, up.getChainIdCalls())
	p.latestMajorVerifyInProgress.Unlock()

	p.SuggestLatestBlock(5_000_000, time.Now())
	require.Eventually(t, func() bool { return p.LatestBlock() == 5_000_000 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, 1, up.getChainIdCalls())
}

func TestCovPoller_VerifyThenSuggest_StaleSuggestionIsDiscarded(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-suggest-stale", covPollerBlocks(1, 1))
	p.latestBlockShared.TryUpdate(ctx, 1000, time.Now())

	// Queued major suggestion that another path already overtook.
	p.verifyThenSuggestLatestBlock(500, time.Now())
	require.Eventually(t, func() bool {
		if p.latestMajorVerifyInProgress.TryLock() {
			p.latestMajorVerifyInProgress.Unlock()
			return true
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(1000), p.LatestBlock())
	assert.Zero(t, up.getChainIdCalls(), "an overtaken suggestion is not verified")
}

func TestCovPoller_SuggestFinalizedBlock_SkippedWhileUpdateInProgress(t *testing.T) {
	p, _, _ := covPollerNew(t, "cov-suggest-fin-busy", covPollerBlocks(1, 1))

	p.finalizedUpdateInProgress.Lock()
	p.SuggestFinalizedBlock(500, time.Now())
	assert.Zero(t, p.FinalizedBlock(), "a concurrent suggestion is dropped synchronously")
	p.finalizedUpdateInProgress.Unlock()

	p.SuggestFinalizedBlock(500, time.Now())
	require.Eventually(t, func() bool { return p.FinalizedBlock() == 500 }, 5*time.Second, 5*time.Millisecond)

	p.SuggestFinalizedBlock(400, time.Now())
	require.Eventually(t, func() bool {
		if p.finalizedUpdateInProgress.TryLock() {
			p.finalizedUpdateInProgress.Unlock()
			return true
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(500), p.FinalizedBlock(), "lower finalized suggestions never move the head back")
}

func TestCovPoller_OnLatestBlock_FiresForEveryAdvance(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-onlatest", covPollerBlocks(300, 1))
	got := make(chan int64, 8)
	p.OnLatestBlock(func(v int64) { got <- v })

	p.SuggestLatestBlock(200, time.Now())
	assert.Equal(t, int64(200), <-got)

	// The suggestion made the counter fresh, which meets a number need;
	// a hash need fetches.
	require.NoError(t, p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal).Err)
	assert.Equal(t, int64(300), <-got, "polled advances fire the same callback")
	assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))

	p.SuggestLatestBlock(250, time.Now())
	select {
	case v := <-got:
		t.Fatalf("callback fired for a non-advance: %d", v)
	default:
	}
}

// covPollerDebounce sets the poller's cadence to d.
func covPollerDebounce(p *EvmStatePoller, d time.Duration) {
	p.stateMu.Lock()
	p.debounceInterval = d
	p.stateMu.Unlock()
}

// TestCovPoller_Ask holds the Ask's contract (spec §6.8): one fetch per
// upstream in flight, its outcome to every waiter; any fetch sent within
// the cadence debounces, whatever its outcome; only node failures back off
// further; a panic fails every waiter.
func TestCovPoller_Ask(t *testing.T) {
	t.Run("unusable pollers fetch nothing", func(t *testing.T) {
		var nilPoller *EvmStatePoller
		assert.True(t, nilPoller.IsObjectNull())
		assert.Equal(t, common.AskBackoff, nilPoller.Ask(context.Background(), common.HeadNeedHash, 0, time.Time{}, common.AskRefusal).Outcome)
		assert.Nil(t, nilPoller.GetDiagnostics())

		up := &covPollerUpstream{cfg: &common.UpstreamConfig{Id: "x"}, calls: map[string]int{}}
		bare := &EvmStatePoller{upstream: up}
		assert.False(t, bare.IsObjectNull())
		bare.AskBackground(common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
		bare.OnLatestBlock(func(int64) {})
		assert.Zero(t, up.callCount("eth_getBlockByNumber"), "no shared counter, nothing to refresh")
	})

	t.Run("every waiter gets the one fetch's answer", func(t *testing.T) {
		release := make(chan struct{})
		p, up, ctx := covPollerNew(t, "cov-ask-join", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
			<-release
			return covPollerBlocks(77, 1)(method, params)
		})
		// A cadence far shorter than the fetch: a fetch in flight is
		// joined however old it is.
		covPollerDebounce(p, time.Millisecond)
		const waiters = 20
		answers := make(chan common.HeadAnswer, waiters)
		for range waiters {
			go func() { answers <- p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal) }()
		}
		require.Eventually(t, func() bool { return up.callCount("eth_getBlockByNumber") == 1 }, 5*time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		close(release)
		outcomes := map[common.AskOutcome]int{}
		for range waiters {
			a := <-answers
			require.NoError(t, a.Err)
			assert.Equal(t, int64(77), a.Block)
			require.NotNil(t, a.Header)
			assert.Contains(t, string(a.Header.Raw()), `"number":"0x4d"`)
			outcomes[a.Outcome]++
		}
		assert.Equal(t, map[common.AskOutcome]int{common.AskFetched: 1, common.AskInflight: waiters - 1}, outcomes)
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"), "one fetch for every waiter")
	})

	t.Run("an answer within the cadence debounces; the counter meets a number need", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-debounce", covPollerBlocks(42, 1))
		covPollerDebounce(p, time.Hour)
		first := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
		require.NoError(t, first.Err)
		assert.Equal(t, common.AskFetched, first.Outcome)
		again := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskInflight, again.Outcome)
		assert.Equal(t, first.Header, again.Header)
		assert.Equal(t, common.AskSharedFresh, p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal).Outcome)
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
	})

	t.Run("the caller's pace debounces; a fork need takes only a fork fetch", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-pace", covPollerBlocks(42, 1))
		const cadence = 20 * time.Millisecond
		covPollerDebounce(p, cadence)
		first := p.Ask(ctx, common.HeadNeedHash, time.Hour, time.Time{}, common.AskRefusal)
		require.NoError(t, first.Err)
		require.Equal(t, common.AskFetched, first.Outcome)
		assert.WithinDuration(t, first.At.Add(time.Hour), first.Next, time.Millisecond, "Next is a pace after the send")
		time.Sleep(2 * cadence)
		paced := p.Ask(ctx, common.HeadNeedHash, time.Hour, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskInflight, paced.Outcome, "a fetch within the caller's pace meets it past the cadence")
		assert.Equal(t, common.AskSharedFresh, p.Ask(ctx, common.HeadNeedNumber, time.Hour, time.Time{}, common.AskRefusal).Outcome)
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
		assert.Equal(t, common.AskFetched, p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock).Outcome, "pace 0 is the cadence")
		assert.Equal(t, 2, up.callCount("eth_getBlockByNumber"))

		fork := p.Ask(ctx, common.HeadNeedFork, time.Hour, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskFetched, fork.Outcome, "a plain fetch never meets a fork need")
		assert.Equal(t, common.AskInflight, p.Ask(ctx, common.HeadNeedFork, time.Hour, time.Time{}, common.AskRefusal).Outcome)
		assert.Equal(t, common.AskInflight, p.Ask(ctx, common.HeadNeedHash, time.Hour, time.Time{}, common.AskRefusal).Outcome, "a fork fetch meets a hash need")
		assert.Equal(t, 3, up.callCount("eth_getBlockByNumber"))
		assert.Equal(t, common.AskFetched, p.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle).Outcome, "pace 0: only a fetch sent after the Ask")
		assert.Equal(t, 4, up.callCount("eth_getBlockByNumber"))
	})

	t.Run("node failures back off; the backoff ends with the next answer", func(t *testing.T) {
		var failing sync.Mutex
		fail := true
		p, up, ctx := covPollerNew(t, "cov-ask-backoff", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
			failing.Lock()
			defer failing.Unlock()
			if fail {
				return nil, common.NewErrEndpointServerSideException(errors.New("boom"), nil, 500)
			}
			return covPollerBlocks(9, 1)(method, params)
		})
		const cadence = 50 * time.Millisecond
		covPollerDebounce(p, cadence)
		a := p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
		require.Error(t, a.Err)
		assert.Equal(t, common.AskFetched, a.Outcome)
		assert.Equal(t, 2*cadence, p.BackedOffCadence(), "the bench reads the backoff")
		b := p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskInflight, b.Outcome, "within the cadence the failure is the outcome")
		assert.Error(t, b.Err)
		time.Sleep(cadence)
		c := p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskBackoff, c.Outcome)
		assert.NoError(t, c.Err, "a backoff fetches nothing and fails nothing")
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
		settle := p.Ask(ctx, common.HeadNeedNumber, 0, a.At, common.AskSettle)
		assert.Equal(t, common.AskBackoff, settle.Outcome, "a caller that took the failed fetch waits out the backoff too")
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
		time.Sleep(cadence)
		failing.Lock()
		fail = false
		failing.Unlock()
		d := p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal)
		require.NoError(t, d.Err)
		assert.Equal(t, common.AskFetched, d.Outcome)
		assert.Equal(t, int64(9), d.Block)
		assert.Equal(t, cadence, p.backoff())
	})

	t.Run("a benched upstream's polls that bring no new head back off; a new head ends it", func(t *testing.T) {
		prevMax := AskMaxBackoff.Load()
		AskMaxBackoff.Store(100 * time.Millisecond)
		t.Cleanup(func() { AskMaxBackoff.Store(prevMax) })
		var head atomic.Int64
		var moving atomic.Bool
		head.Store(100)
		var tags sync.Map
		fetched := func(tag string) int64 {
			n, _ := tags.LoadOrStore(tag, new(atomic.Int64))
			return n.(*atomic.Int64).Load()
		}
		p, up, ctx := covPollerNew(t, "frozen-archive", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
			tag := covPollerBlockTag(params)
			n, _ := tags.LoadOrStore(tag, new(atomic.Int64))
			n.(*atomic.Int64).Add(1)
			if tag == "latest" && moving.Load() {
				return covPollerBlock(head.Add(1)), nil
			}
			return covPollerBlocks(head.Load(), 90)(method, params)
		})
		const cadence = 10 * time.Millisecond
		covPollerDebounce(p, cadence)
		start := time.Now()
		var clock atomic.Int64
		p.tracker.SetClockForTest(func() time.Time { return start.Add(time.Duration(clock.Load())) })
		idleAsks := promUtil.ToFloat64(telemetry.MetricHeadAskTotal.WithLabelValues("test", p.netLabel(), p.upstream.Id(), string(common.AskClock), "idle"))

		// Every round Asks the head as the block clock does and polls
		// finalized; it counts the node's fetches of each.
		var outcomes map[common.AskOutcome]int
		poll := func(d time.Duration) (latest, finalized int64) {
			l0, f0 := fetched("latest"), fetched("finalized")
			outcomes = map[common.AskOutcome]int{}
			for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Millisecond) {
				outcomes[p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock).Outcome]++
				_, err := p.PollFinalizedBlockNumber(ctx)
				require.NoError(t, err)
			}
			return fetched("latest") - l0, fetched("finalized") - f0
		}
		const window = 500 * time.Millisecond
		atCadence := int64(window / (cadence + time.Millisecond))

		latest, finalized := poll(window)
		assert.Greater(t, latest, atCadence/2, "an upstream not benched keeps its cadence with an unchanged head")
		assert.Greater(t, finalized, atCadence/2)
		assert.False(t, p.HeadBackingOff())
		assert.Equal(t, cadence, p.backoff(), "no idle streak without a bench")

		// A peer moves for longer than the stall window while the node's
		// head stays at 100: the tracker benches it. The peer then leads by
		// far more than the node moves below, so the node stays benched.
		peer := &covPollerUpstream{cfg: &common.UpstreamConfig{Id: "rpc-a", Type: common.UpstreamTypeEvm, Evm: &common.EvmUpstreamConfig{ChainId: 123}}, calls: map[string]int{}}
		p.tracker.SetLatestBlockNumber(peer, 100, 1_700_000_100)
		top := int64(100)
		for !p.tracker.IsHeadBenched(up) {
			require.Less(t, top, int64(400), "a head stuck behind a moving peer is benched")
			top++
			clock.Add(int64(time.Second))
			p.tracker.SetLatestBlockNumber(peer, top, 1_700_000_000+top)
		}
		top += 500
		clock.Add(int64(time.Second))
		p.tracker.SetLatestBlockNumber(peer, top, 1_700_000_000+top)
		require.True(t, p.tracker.IsHeadBenched(up))

		latest, finalized = poll(window)
		assert.Less(t, latest, atCadence/4, "a benched node whose head stays is fetched far less often than its cadence")
		assert.Less(t, finalized, atCadence/4, "the finalized poll waits as long")
		assert.Positive(t, outcomes[common.AskBackoff], "callers read an idle wait as a backoff")
		p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		assert.True(t, p.HeadBackingOff(), "the block clock skips it while it waits")
		assert.Equal(t, AskMaxBackoff.Load(), p.BackedOffCadence(), "the bench reads the idle wait")
		assert.Greater(t, promUtil.ToFloat64(telemetry.MetricHeadAskTotal.WithLabelValues("test", p.netLabel(), p.upstream.Id(), string(common.AskClock), "idle")), idleAsks,
			"the ask metric tells an idle wait from a failure backoff")

		// The node moves again: it is fetched at most one backoff later,
		// and the first new head ends the wait while it is still benched.
		moving.Store(true)
		moved := fetched("latest")
		for deadline := time.Now().Add(time.Second); fetched("latest") == moved; time.Sleep(time.Millisecond) {
			require.True(t, time.Now().Before(deadline), "a node that moves again is fetched within one backoff")
			p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		}
		require.True(t, p.tracker.IsHeadBenched(up), "still benched: the new head alone ends the wait")
		assert.Equal(t, cadence, p.backoff())
		latest, _ = poll(window)
		assert.Greater(t, latest, atCadence/3, "a node that moves again is fetched at its cadence")
		assert.Equal(t, cadence, p.backoff())
		assert.False(t, p.HeadBackingOff())

		// It stops again and waits; then it reaches the peer and rejoins:
		// the cleared bench ends the wait at once, with no fetch.
		moving.Store(false)
		poll(window)
		p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.True(t, p.HeadBackingOff())
		before := fetched("latest")
		p.tracker.SetLatestBlockNumber(up, top, 1_700_000_000+top)
		require.False(t, p.tracker.IsHeadBenched(up), "a head that reached the peer rejoins")
		assert.False(t, p.HeadBackingOff(), "a cleared bench ends the idle wait")
		assert.Equal(t, cadence, p.backoff())
		assert.Equal(t, before, fetched("latest"))
	})

	t.Run("a panic fails every waiter, debounces one cadence, never backs off", func(t *testing.T) {
		release := make(chan struct{})
		var panicking sync.Mutex
		explode := true
		p, up, ctx := covPollerNew(t, "cov-ask-panic", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
			panicking.Lock()
			boom := explode
			panicking.Unlock()
			if boom {
				<-release
				panic("vendor client bug")
			}
			return covPollerBlocks(5, 1)(method, params)
		})
		const cadence = 300 * time.Millisecond
		covPollerDebounce(p, cadence)
		panics := telemetry.MetricUnexpectedPanicTotal.WithLabelValues("head-ask",
			"project:test network:n/a upstream:cov-ask-panic where:fetch", common.ErrorFingerprint("vendor client bug"))
		before := promUtil.ToFloat64(panics)
		answers := make(chan common.HeadAnswer, 3)
		for range 3 {
			go func() { answers <- p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal) }()
		}
		require.Eventually(t, func() bool { return up.callCount("eth_getBlockByNumber") == 1 }, 5*time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		close(release)
		for range 3 {
			a := <-answers
			require.ErrorContains(t, a.Err, "panicked")
			assert.Nil(t, a.Header)
		}
		assert.Equal(t, before+1, promUtil.ToFloat64(panics))
		panicking.Lock()
		explode = false
		panicking.Unlock()
		again := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
		assert.Equal(t, common.AskInflight, again.Outcome, "a failed fetch debounces for its cadence")
		require.ErrorContains(t, again.Err, "panicked")
		assert.Equal(t, cadence, p.backoff(), "only node failures back off")
		time.Sleep(cadence)
		a := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
		require.NoError(t, a.Err)
		assert.Equal(t, common.AskFetched, a.Outcome)
		assert.Equal(t, int64(5), a.Block)
	})

	// joinBlocklessRead is p's Ask that joins a client read of latest in
	// flight, which a hedge then cancels before it answers.
	joinBlocklessRead := func(t *testing.T, p *EvmStatePoller, ctx context.Context) (common.HeadAnswer, time.Time) {
		t.Helper()
		joined := make(chan struct{}, 1)
		hook := func(e *EvmStatePoller, m AskMet) {
			if e == p && m.Outcome == common.AskInflight {
				select {
				case joined <- struct{}{}:
				default:
				}
			}
		}
		AskHook.Store(&hook)
		defer AskHook.Store(nil)
		sent := time.Now()
		end := p.ReadLatest(sent)
		answers := make(chan common.HeadAnswer, 1)
		go func() { answers <- p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock) }()
		<-joined
		end(nil, false)
		return <-answers, sent
	}

	t.Run("an Ask that joins a client read that brings no block fetches", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-join-read", covPollerBlocks(42, 1))
		covPollerDebounce(p, time.Hour)
		a, sent := joinBlocklessRead(t, p, ctx)
		require.NoError(t, a.Err, "the read is no fetch of the Ask's")
		require.NotNil(t, a.Header, "the Ask fetches the head itself")
		assert.True(t, a.At.After(sent), "its evidence is its own fetch, sent after the read")
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"))
	})

	t.Run("an Ask that joins a client read that brings no block keeps the debounce and the backoff", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-join-read-paced", covPollerBlocks(42, 1))
		covPollerDebounce(p, time.Hour)
		first := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.Equal(t, common.AskFetched, first.Outcome)
		a, _ := joinBlocklessRead(t, p, ctx)
		require.NoError(t, a.Err)
		assert.Equal(t, first.At, a.At, "the fetch before the read meets the Ask within the cadence")
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"), "no fetch within the cadence")

		failing, fup, fctx := covPollerNew(t, "cov-ask-join-read-failing", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, common.NewErrEndpointServerSideException(errors.New("boom"), nil, 500)
		})
		const cadence = 50 * time.Millisecond
		covPollerDebounce(failing, cadence)
		require.Error(t, failing.Ask(fctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock).Err)
		time.Sleep(cadence)
		b, _ := joinBlocklessRead(t, failing, fctx)
		assert.Equal(t, common.AskBackoff, b.Outcome, "the failure's backoff holds")
		assert.Equal(t, 1, fup.callCount("eth_getBlockByNumber"), "a backoff fetches nothing")
		// Even with no prior fork fetch (lastFork == nil), a fork Ask under
		// failure backoff reports AskBackoff and a non-zero Next.
		forkBackoff := failing.Ask(fctx, common.HeadNeedFork, cadence, time.Time{}, common.AskClock)
		assert.Equal(t, common.AskBackoff, forkBackoff.Outcome)
		assert.False(t, forkBackoff.Next.IsZero(), "fork Ask under backoff reports backoff end time")
		// An in-flight client ReadLatest after an expired failure must not
		// reset the failure's timestamp and make HeadBackingOff read true.
		time.Sleep(2 * cadence)
		require.False(t, failing.HeadBackingOff(), "backoff already ended")
		endRead := failing.ReadLatest(time.Now())
		assert.False(t, failing.HeadBackingOff(), "an in-flight client read does not revive an expired failure backoff")
		endRead(nil, false)
	})

	t.Run("eRPC's own refusals are no failed poll and never back off", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-refused", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, common.NewErrFailsafeCircuitBreakerOpen(common.ScopeUpstream, nil, nil)
		})
		in := &covPollerIntake{}
		p.BindIntake(in)
		const cadence = 20 * time.Millisecond
		covPollerDebounce(p, cadence)
		for range 3 {
			require.Error(t, p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal).Err)
			time.Sleep(cadence)
		}
		assert.Equal(t, 3, up.callCount("eth_getBlockByNumber"))
		assert.Zero(t, in.failed.Load(), "an open breaker is no node failure: the vote never expires on it")
		assert.Equal(t, cadence, p.backoff())
	})

	t.Run("a client read that brought no block leaves the last fetch", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-ask-read-cancel", covPollerBlocks(42, 1))
		const cadence = 20 * time.Millisecond
		covPollerDebounce(p, cadence)
		first := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.Equal(t, common.AskFetched, first.Outcome)
		time.Sleep(2 * cadence)

		// A hedge cancels the client's read of latest before it answers.
		assert.Nil(t, p.ReadLatest(time.Now())(nil, false))
		assert.Equal(t, first.At, p.LatestAskAt(), "the cancelled read is no Ask's evidence")

		next := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskClock)
		require.NoError(t, next.Err)
		assert.Equal(t, common.AskFetched, next.Outcome, "the next turn fetches")
		assert.Equal(t, 2, up.callCount("eth_getBlockByNumber"))

		// A fork Ask queued behind a read that then brings no block takes
		// its own fetch, which stays the last: the read's end restores
		// nothing over it.
		end := p.ReadLatest(time.Now())
		forked := make(chan common.HeadAnswer, 1)
		go func() { forked <- p.Ask(ctx, common.HeadNeedFork, 0, time.Time{}, common.AskSettle) }()
		require.Eventually(t, func() bool {
			p.headAsk.mu.Lock()
			defer p.headAsk.mu.Unlock()
			return p.headAsk.inflight != nil && p.headAsk.inflight.next != nil
		}, 5*time.Second, time.Millisecond)
		end(nil, false)
		fork := <-forked
		require.NoError(t, fork.Err)
		assert.Equal(t, fork.At, p.LatestAskAt(), "the fork fetch is the last")
		assert.Equal(t, 3, up.callCount("eth_getBlockByNumber"), "one fetch for the fork Ask")
	})
}

// covPollerIntake counts the poller's intake calls and keeps the last
// polled header.
type covPollerIntake struct {
	polled, failed atomic.Int32
	mu             sync.Mutex
	header         SourceHeader
	malformed      error
	// refuse: intake drops every header, as for a cordoned upstream.
	refuse bool
}

func (i *covPollerIntake) Observe(o Observation) bool {
	i.polled.Add(1)
	i.mu.Lock()
	i.header, i.malformed = o.Header, o.Malformed
	i.mu.Unlock()
	return !i.refuse
}
func (i *covPollerIntake) PollFailed(string, time.Time)         { i.failed.Add(1) }
func (i *covPollerIntake) PolledFinalized(string, SourceHeader) {}
func (i *covPollerIntake) PushSource(string) bool               { return false }

// A counter another path keeps fresh meets a number need, but never a hash
// need: its local fetch still runs, so this instance keeps sampling block
// time from its own polls (spec §6.7, §6.8).
func TestCovPoller_AskHashNeedSamplesThroughFreshCounter(t *testing.T) {
	var mu sync.Mutex
	head := int64(100)
	p, up, ctx := covPollerNew(t, "cov-ask-sample", func(string, []interface{}) (*common.NormalizedResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		return covPollerBlock(head), nil
	})
	const cadence = 20 * time.Millisecond
	covPollerDebounce(p, cadence)
	for n := int64(100); n < 110; n++ {
		time.Sleep(cadence + 5*time.Millisecond)
		mu.Lock()
		head = n
		mu.Unlock()
		p.latestBlockShared.TryUpdate(ctx, n, time.Now())
		calls := up.callCount("eth_getBlockByNumber")
		require.Equal(t, common.AskSharedFresh, p.Ask(ctx, common.HeadNeedNumber, 0, time.Time{}, common.AskRefusal).Outcome)
		require.Equal(t, calls, up.callCount("eth_getBlockByNumber"), "a fresh counter meets a number need")
		require.Equal(t, common.AskFetched, p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal).Outcome)
		require.Equal(t, calls+1, up.callCount("eth_getBlockByNumber"), "a fresh counter never meets a hash need")
	}
	assert.Equal(t, time.Second, p.tracker.GetNetworkBlockTime(up.NetworkId()), "block time sampled from the local fetches")
}

// ---------------------------------------------------------------------------
// Shared state integration, config, diagnostics
// ---------------------------------------------------------------------------

func TestCovPoller_LargeRollbackIsReportedToTracker(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-rollback-gauge", covPollerBlocks(1, 1))

	p.latestBlockShared.TryUpdate(ctx, 10_000, time.Now())
	p.finalizedBlockShared.TryUpdate(ctx, 9_000, time.Now())

	// A node frozen far behind repeats one value: never applied, never reported.
	for range 3 {
		p.latestBlockShared.TryUpdate(ctx, 2_999, time.Now())
		p.finalizedBlockShared.TryUpdate(ctx, 1_999, time.Now())
	}
	require.Equal(t, int64(10_000), p.LatestBlock())
	require.Equal(t, int64(9_000), p.FinalizedBlock())

	// A real reorg/correction moves on from its new height: applied and reported.
	p.latestBlockShared.TryUpdate(ctx, 3_000, time.Now())
	p.finalizedBlockShared.TryUpdate(ctx, 2_000, time.Now())

	assert.Equal(t, int64(3_000), p.LatestBlock())
	assert.Equal(t, int64(2_000), p.FinalizedBlock())
	latestGauge := telemetry.MetricUpstreamBlockHeadLargeRollback.WithLabelValues("test", up.VendorName(), up.NetworkLabel(), up.Id(), "latest")
	finalizedGauge := telemetry.MetricUpstreamBlockHeadLargeRollback.WithLabelValues("test", up.VendorName(), up.NetworkLabel(), up.Id(), "finalized")
	assert.Equal(t, float64(7_000), promUtil.ToFloat64(latestGauge))
	assert.Equal(t, float64(7_000), promUtil.ToFloat64(finalizedGauge))

	// The rollback write (spec §14): a 50-block rewind, inside the noise
	// tolerance, moves the counter and the tracker's head, and is no
	// rollback misbehaviour.
	p.RewindLatestBlock(2_950)
	assert.Equal(t, int64(2_950), p.LatestBlock())
	assert.Equal(t, float64(7_000), promUtil.ToFloat64(latestGauge), "a rewind records no large rollback")
	latest := telemetry.MetricUpstreamLatestBlockNumber.WithLabelValues("test", up.VendorName(), up.NetworkLabel(), up.Id())
	assert.Equal(t, float64(2_950), promUtil.ToFloat64(latest))

	// A header intake refused (a cordoned upstream's, another chain's) is
	// no report of the upstream's head: block 1, far below, lowers nothing.
	p.BindIntake(&covPollerIntake{refuse: true})
	a := p.Ask(ctx, common.HeadNeedHash, 0, time.Time{}, common.AskRefusal)
	require.NoError(t, a.Err)
	require.Nil(t, a.Header, "intake refused the header")
	assert.Equal(t, float64(2_950), promUtil.ToFloat64(latest), "the tracker keeps the upstream's head")
}

func TestCovPoller_SetNetworkConfig(t *testing.T) {
	p, _, _ := covPollerNew(t, "cov-netcfg", covPollerBlocks(1, 1))

	p.SetNetworkConfig(nil)
	p.SetNetworkConfig(&common.NetworkConfig{Architecture: common.ArchitectureEvm})
	assert.Nil(t, p.cfg, "nil configs are ignored")
	assert.Equal(t, "n/a", p.networkLabel)

	p.SetNetworkConfig(&common.NetworkConfig{Architecture: common.ArchitectureEvm, Evm: &common.EvmNetworkConfig{ChainId: 123}})
	assert.Equal(t, "evm:123", p.networkLabel)

	p.SetNetworkConfig(&common.NetworkConfig{Architecture: common.ArchitectureEvm, Alias: "mainnet", Evm: &common.EvmNetworkConfig{ChainId: 123}})
	assert.Equal(t, "mainnet", p.networkLabel, "alias wins over the network id")
}

func TestCovPoller_GetDiagnostics_OperatorSkipAndEarliest(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-diag", covPollerHistory(100, 42))
	skip := true
	up.cfg.Evm.SkipSyncingCheck = &skip

	_, err := p.PollEarliestBlockNumber(ctx, common.EvmProbeBlockHeader, time.Hour)
	require.NoError(t, err)

	d := p.GetDiagnostics()
	assert.True(t, d.SkipSyncingCheck, "operator-configured skip is reflected")
	assert.NotEmpty(t, d.SyncingCheckError)
	require.Contains(t, d.EarliestByProbe, common.EvmProbeBlockHeader)
	info := d.EarliestByProbe[common.EvmProbeBlockHeader]
	assert.Equal(t, int64(42), info.EarliestBlock)
	assert.False(t, info.SchedulerRunning)
	assert.Equal(t, int64(100), d.LatestBlock)
	assert.False(t, d.Enabled)

	// Health checks read diagnostics while an upstream bootstraps.
	up.cfg.Evm.StatePollerInterval = common.Duration(time.Hour)
	stop := make(chan struct{})
	read := make(chan struct{})
	go func() {
		defer close(read)
		for {
			select {
			case <-stop:
				return
			default:
				_ = p.GetDiagnostics()
			}
		}
	}()
	_ = p.Bootstrap(ctx) // the scripted node answers no finalized tag
	close(stop)
	<-read
	assert.True(t, p.GetDiagnostics().Enabled)
}

// ---------------------------------------------------------------------------
// Syncing detection
// ---------------------------------------------------------------------------

func TestCovPoller_FetchSyncingState(t *testing.T) {
	cases := []struct {
		name    string
		resp    *common.NormalizedResponse
		err     error
		syncing bool
		wantErr string
	}{
		{name: "bool true", resp: covPollerResult(`true`), syncing: true},
		{name: "bool false", resp: covPollerResult(`false`)},
		{name: "geth progress object", resp: covPollerResult(`{"currentBlock":"0x10","highestBlock":"0x20"}`), syncing: true},
		{name: "arbitrum msgCount", resp: covPollerResult(`{"msgCount":12}`), syncing: true},
		{name: "Ok true", resp: covPollerResult(`{"Ok":true}`)},
		{name: "Ok false", resp: covPollerResult(`{"Ok":false}`), syncing: true},
		{name: "ok true", resp: covPollerResult(`{"ok":true}`)},
		{name: "ok false", resp: covPollerResult(`{"ok":false}`), syncing: true},
		{name: "unknown object", resp: covPollerResult(`{"foo":1}`), wantErr: "cannot parse syncing state"},
		{name: "string result", resp: covPollerResult(`"yes"`), wantErr: "cannot parse syncing state"},
		{name: "not json", resp: covPollerResult(`nope`), wantErr: "cannot parse syncing state"},
		{name: "json-rpc error", resp: covPollerRpcError(-32601, "the method eth_syncing does not exist/is not available"), wantErr: "does not exist/is not available"},
		{name: "unsupported", err: common.NewErrEndpointUnsupported(errors.New("no")), wantErr: "does not support"},
		{name: "client error", err: common.NewErrEndpointClientSideException(errors.New("bad")), wantErr: "client-side"},
		{name: "server error keeps checking", err: common.NewErrEndpointServerSideException(errors.New("down"), nil, 503), wantErr: "internal error on remote endpoint"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, ctx := covPollerNew(t, "cov-syncing", func(string, []interface{}) (*common.NormalizedResponse, error) {
				return tc.resp, tc.err
			})
			syncing, err := p.fetchSyncingState(ctx)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.syncing, syncing)
			}
			assert.False(t, p.GetDiagnostics().SkipSyncingCheck, "one refusal never gives the syncing check up")
		})
	}
}

func TestCovPoller_Poll_SyncingStateTransitions(t *testing.T) {
	var mu sync.Mutex
	syncing := true
	h := func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		if method == "eth_syncing" {
			mu.Lock()
			defer mu.Unlock()
			return covPollerResult(fmt.Sprintf("%t", syncing)), nil
		}
		return covPollerBlocks(100, 90)(method, params)
	}
	setSyncing := func(v bool) {
		mu.Lock()
		syncing = v
		mu.Unlock()
	}
	p, up, ctx := covPollerNew(t, "cov-syncing-poll", h)

	require.NoError(t, p.Poll(ctx))
	assert.Equal(t, common.EvmSyncingStateSyncing, p.SyncingState())
	assert.Equal(t, int64(100), p.LatestBlock())
	assert.Equal(t, int64(90), p.FinalizedBlock())

	setSyncing(false)
	require.NoError(t, p.Poll(ctx))
	assert.Equal(t, common.EvmSyncingStateUnknown, p.SyncingState(), "one 'synced' answer is not yet trusted")

	setSyncing(true)
	require.NoError(t, p.Poll(ctx))
	assert.Equal(t, common.EvmSyncingStateSyncing, p.SyncingState(), "a syncing answer resets confirmations")

	setSyncing(false)
	for range FullySyncedThreshold - 2 {
		require.NoError(t, p.Poll(ctx))
		assert.Equal(t, common.EvmSyncingStateUnknown, p.SyncingState())
	}
	require.NoError(t, p.Poll(ctx))
	assert.Equal(t, common.EvmSyncingStateNotSyncing, p.SyncingState())

	calls := up.callCount("eth_syncing")
	require.NoError(t, p.Poll(ctx))
	assert.Equal(t, calls, up.callCount("eth_syncing"), "fully synced nodes are not asked again")

	p.SetSyncingState(common.EvmSyncingStateSyncing)
	assert.Equal(t, common.EvmSyncingStateSyncing, p.SyncingState())
}

func TestCovPoller_Poll_JoinsErrorsFromEachTracker(t *testing.T) {
	p, _, ctx := covPollerNew(t, "cov-poll-errs", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
		switch method {
		case "eth_getBlockByNumber":
			if covPollerBlockTag(params) == "latest" {
				return nil, common.NewErrEndpointServerSideException(errors.New("latest down"), nil, 502)
			}
			return covPollerBlock(90), nil
		case "eth_syncing":
			return nil, common.NewErrEndpointServerSideException(errors.New("syncing down"), nil, 502)
		}
		return nil, errors.New("unexpected")
	})

	err := p.Poll(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "latest down")
	assert.Contains(t, err.Error(), "syncing down")
	assert.Equal(t, int64(90), p.FinalizedBlock(), "a healthy tracker still updates when others fail")
	assert.Equal(t, common.EvmSyncingStateUnknown, p.SyncingState())
}

// ---------------------------------------------------------------------------
// Earliest block detection
// ---------------------------------------------------------------------------

func TestCovPoller_PollEarliestBlockNumber(t *testing.T) {
	t.Run("bootstraps latest then binary-searches the earliest block", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-earliest-ok", covPollerHistory(100, 42))
		assert.Zero(t, p.EarliestBlock(common.EvmProbeBlockHeader), "unknown probe reads as 0")

		v, err := p.PollEarliestBlockNumber(ctx, common.EvmProbeBlockHeader, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(42), v)
		assert.Equal(t, int64(42), p.EarliestBlock(common.EvmProbeBlockHeader))
		assert.Equal(t, int64(100), p.LatestBlock())

		calls := up.callCount("eth_getBlockByNumber")
		v, err = p.PollEarliestBlockNumber(ctx, common.EvmProbeBlockHeader, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(42), v)
		assert.Equal(t, calls, up.callCount("eth_getBlockByNumber"), "fresh earliest is served without probing")
	})

	t.Run("latest unavailable fails the detection", func(t *testing.T) {
		p, _, ctx := covPollerNew(t, "cov-earliest-nolatest", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, common.NewErrEndpointServerSideException(errors.New("latest down"), nil, 502)
		})
		_, err := p.PollEarliestBlockNumber(ctx, common.EvmProbeBlockHeader, time.Hour)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "latest down")
		assert.Zero(t, p.EarliestBlock(common.EvmProbeBlockHeader))
	})

	t.Run("latest empty yields no earliest bound", func(t *testing.T) {
		p, _, ctx := covPollerNew(t, "cov-earliest-emptylatest", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return covPollerResult(`null`), nil
		})
		v, err := p.PollEarliestBlockNumber(ctx, common.EvmProbeBlockHeader, time.Hour)
		require.NoError(t, err)
		assert.Zero(t, v)
	})
}

func TestCovPoller_InitializeEarliestDetection(t *testing.T) {
	plus := int64(0)
	availability := func() *common.EvmBlockAvailabilityConfig {
		return &common.EvmBlockAvailabilityConfig{
			Lower: &common.EvmAvailabilityBoundConfig{EarliestBlockPlus: &plus, UpdateRate: common.Duration(time.Hour)},
			Upper: &common.EvmAvailabilityBoundConfig{EarliestBlockPlus: &plus, UpdateRate: common.Duration(30 * time.Minute)},
		}
	}

	t.Run("latest poll error skips this cycle", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-init-err", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return nil, common.NewErrEndpointServerSideException(errors.New("down"), nil, 502)
		})
		up.cfg.Evm.BlockAvailability = availability()
		p.initializeEarliestBlockDetectionAndStartScheduler(ctx)
		assert.Nil(t, p.GetDiagnostics().EarliestByProbe)
		assert.Equal(t, 1, up.callCount("eth_getBlockByNumber"), "only the latest poll was attempted")
	})

	t.Run("latest still empty skips this cycle", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-init-empty", func(string, []interface{}) (*common.NormalizedResponse, error) {
			return covPollerResult(`null`), nil
		})
		up.cfg.Evm.BlockAvailability = availability()
		p.initializeEarliestBlockDetectionAndStartScheduler(ctx)
		assert.Nil(t, p.GetDiagnostics().EarliestByProbe)
	})

	t.Run("detects once and starts one scheduler per probe", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-init-ok", covPollerHistory(100, 42))
		up.cfg.Evm.BlockAvailability = availability()

		p.initializeEarliestBlockDetectionAndStartScheduler(ctx)
		d := p.GetDiagnostics()
		require.Contains(t, d.EarliestByProbe, common.EvmProbeBlockHeader, "an empty probe defaults to blockHeader")
		assert.Equal(t, int64(42), d.EarliestByProbe[common.EvmProbeBlockHeader].EarliestBlock)
		assert.True(t, d.EarliestByProbe[common.EvmProbeBlockHeader].SchedulerRunning)

		calls := up.callCount("eth_getBlockByNumber")
		p.initializeEarliestBlockDetectionAndStartScheduler(ctx)
		assert.Equal(t, calls, up.callCount("eth_getBlockByNumber"), "initial detection runs once per instance")
	})
}

// ---------------------------------------------------------------------------
// Availability probes
// ---------------------------------------------------------------------------

func TestCovPoller_BinarySearchEarliest_Bounds(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-bsearch", covPollerHistory(1000, 321))

	v, err := p.binarySearchEarliest(ctx, "", -10, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(321), v, "empty probe defaults to blockHeader and negative low is clamped")

	calls := up.callCount("eth_getBlockByNumber")
	v, err = p.binarySearchEarliest(ctx, common.EvmProbeBlockHeader, 0, -1)
	require.NoError(t, err)
	assert.Zero(t, v)
	assert.Equal(t, calls, up.callCount("eth_getBlockByNumber"), "an empty range probes nothing")

	p2, _, _ := covPollerNew(t, "cov-bsearch-genesis", covPollerHistory(1000, 1))
	v, err = p2.binarySearchEarliest(ctx, common.EvmProbeBlockHeader, 0, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(1), v, "block-1 fast path")
}

func TestCovPoller_CheckProbe_DispatchAndUnknown(t *testing.T) {
	p, up, ctx := covPollerNew(t, "cov-probe-dispatch", covPollerHistory(1000, 0))

	ok, unsupported, err := p.checkProbe(ctx, "", 5)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.False(t, unsupported)

	before := up.callCount("eth_getBlockByNumber")
	ok, unsupported, err = p.checkProbe(ctx, "bogusProbe", 5)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.True(t, unsupported, "unknown probes report unsupported")
	assert.Equal(t, before, up.callCount("eth_getBlockByNumber"))
}

func TestCovPoller_CheckBlockHeaderProbe(t *testing.T) {
	cases := []struct {
		name  string
		block int64
		resp  *common.NormalizedResponse
		err   error
		want  bool
	}{
		{name: "negative block", block: -1, want: false},
		{name: "rpc error", block: 5, resp: covPollerRpcError(-32000, "missing trie node")},
		{name: "null", block: 5, resp: covPollerResult(`null`)},
		{name: "transport error", block: 5, err: errors.New("dial tcp: connection refused")},
		{name: "available", block: 5, resp: covPollerBlock(5), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-probe-header", func(string, []interface{}) (*common.NormalizedResponse, error) {
				return tc.resp, tc.err
			})
			ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeBlockHeader, tc.block)
			require.NoError(t, err)
			assert.False(t, unsupported)
			assert.Equal(t, tc.want, ok)
			if tc.block < 0 {
				assert.Zero(t, up.callCount("eth_getBlockByNumber"))
			}
		})
	}
}

func TestCovPoller_CheckEventLogsProbe(t *testing.T) {
	type logsResp struct {
		resp *common.NormalizedResponse
		err  error
	}
	cases := []struct {
		name        string
		block       int64
		header      *common.NormalizedResponse
		logs        *logsResp
		ok          bool
		unsupported bool
	}{
		{name: "negative block", block: -1},
		{name: "block missing", block: 5, header: covPollerResult(`null`)},
		{name: "block header rpc error", block: 5, header: covPollerRpcError(-32000, "missing trie node")},
		{name: "block without hash", block: 5, header: covPollerResult(`{"number":"0x5"}`)},
		{name: "one log", block: 5, header: covPollerBlock(5), logs: &logsResp{resp: covPollerResult(`[{"logIndex":"0x0"}]`)}, ok: true},
		{name: "no logs", block: 5, header: covPollerBlock(5), logs: &logsResp{resp: covPollerResult(`[]`)}},
		{name: "non-array result", block: 5, header: covPollerBlock(5), logs: &logsResp{resp: covPollerResult(`{"a":1}`)}},
		{name: "method not found", block: 5, header: covPollerBlock(5), logs: &logsResp{resp: covPollerRpcError(-32601, "the method eth_getLogs does not exist/is not available")}, unsupported: true},
		{name: "other rpc error", block: 5, header: covPollerBlock(5), logs: &logsResp{resp: covPollerRpcError(-32005, "query returned more than 10000 results")}},
		{name: "unsupported error", block: 5, header: covPollerBlock(5), logs: &logsResp{err: common.NewErrEndpointUnsupported(errors.New("no logs"))}, unsupported: true},
		{name: "ignored method", block: 5, header: covPollerBlock(5), logs: &logsResp{err: common.NewErrUpstreamMethodIgnored("eth_getLogs", "u")}, unsupported: true},
		{name: "transport error", block: 5, header: covPollerBlock(5), logs: &logsResp{err: errors.New("i/o timeout")}},
		{name: "empty response", block: 5, header: covPollerBlock(5), logs: &logsResp{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-probe-logs", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
				switch method {
				case "eth_getBlockByNumber":
					return tc.header, nil
				case "eth_getLogs":
					require.NotNil(t, tc.logs, "eth_getLogs must not be called")
					if f, ok := params[0].(map[string]interface{}); ok {
						assert.True(t, strings.HasPrefix(fmt.Sprint(f["blockHash"]), "0x"))
					}
					return tc.logs.resp, tc.logs.err
				}
				return nil, errors.New("unexpected")
			})
			ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeEventLogs, tc.block)
			require.NoError(t, err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.unsupported, unsupported)
			if tc.logs == nil {
				assert.Zero(t, up.callCount("eth_getLogs"))
			}
		})
	}
}

func TestCovPoller_CheckCallStateProbe_FallbackPaths(t *testing.T) {
	cases := []struct {
		name        string
		callErr     error
		balResp     *common.NormalizedResponse
		balErr      error
		ok          bool
		unsupported bool
		balanceUsed bool
	}{
		{name: "eth_call unsupported", callErr: common.NewErrEndpointUnsupported(errors.New("no")), unsupported: true},
		{name: "balance unsupported", callErr: errors.New("execution reverted"), balErr: common.NewErrUpstreamRequestSkipped(errors.New("x"), "u"), unsupported: true, balanceUsed: true},
		{name: "balance transport error", callErr: errors.New("execution reverted"), balErr: errors.New("i/o timeout"), balanceUsed: true},
		{name: "balance rpc error", callErr: errors.New("execution reverted"), balResp: covPollerRpcError(-32000, "missing trie node"), balanceUsed: true},
		{name: "balance null", callErr: errors.New("execution reverted"), balResp: covPollerResult(`null`), balanceUsed: true},
		{name: "balance empty response", callErr: errors.New("execution reverted"), balanceUsed: true},
		{name: "balance answered", callErr: errors.New("execution reverted"), balResp: covPollerResult(`"0x0"`), ok: true, balanceUsed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-probe-callstate", func(method string, params []interface{}) (*common.NormalizedResponse, error) {
				switch method {
				case "eth_call":
					return nil, tc.callErr
				case "eth_getBalance":
					return tc.balResp, tc.balErr
				}
				return nil, errors.New("unexpected")
			})
			ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeCallState, 0x99)
			require.NoError(t, err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.unsupported, unsupported)
			assert.Equal(t, tc.balanceUsed, up.callCount("eth_getBalance") == 1)
		})
	}

	t.Run("negative block", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-probe-callstate-neg", covPollerBlocks(1, 1))
		ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeCallState, -3)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.False(t, unsupported)
		assert.Zero(t, up.callCount("eth_call"))
	})
}

func TestCovPoller_CheckTraceDataProbe(t *testing.T) {
	notFound := func(m string) *common.NormalizedResponse {
		return covPollerRpcError(-32601, "the method "+m+" does not exist/is not available")
	}
	type ans struct {
		resp *common.NormalizedResponse
		err  error
	}
	cases := []struct {
		name        string
		header      *common.NormalizedResponse
		answers     map[string]ans
		ok          bool
		unsupported bool
		calls       []string
	}{
		{
			name:   "trace_block answers",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block": {resp: covPollerResult(`[{"type":"call"}]`)},
			},
			ok:    true,
			calls: []string{"trace_block"},
		},
		{
			name:   "debug_traceBlockByHash answers after trace_block is missing",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":            {resp: notFound("trace_block")},
				"debug_traceBlockByHash": {resp: covPollerResult(`[{"result":{}}]`)},
			},
			ok:    true,
			calls: []string{"trace_block", "debug_traceBlockByHash"},
		},
		{
			name:   "parity replay answers last",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {err: common.NewErrEndpointUnsupported(errors.New("no"))},
				"debug_traceBlockByHash":        {resp: covPollerResult(`[]`)},
				"trace_replayBlockTransactions": {resp: covPollerResult(`[{"trace":[]}]`)},
			},
			ok:    true,
			calls: []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "all methods unsupported",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {resp: notFound("trace_block")},
				"debug_traceBlockByHash":        {err: common.NewErrUpstreamMethodIgnored("debug_traceBlockByHash", "u")},
				"trace_replayBlockTransactions": {resp: notFound("trace_replayBlockTransactions")},
			},
			unsupported: true,
			calls:       []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "mixed failures are not-available, not unsupported",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {resp: notFound("trace_block")},
				"debug_traceBlockByHash":        {err: errors.New("i/o timeout")},
				"trace_replayBlockTransactions": {resp: covPollerRpcError(-32000, "missing trie node")},
			},
			calls: []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "empty responses",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {},
				"debug_traceBlockByHash":        {resp: covPollerResult(`null`)},
				"trace_replayBlockTransactions": {resp: covPollerResult(`[]`)},
			},
			calls: []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "scalar placeholder replies do not stop trace probe",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {resp: covPollerResult(`"0x"`)},
				"debug_traceBlockByHash":        {resp: covPollerResult(`"0x0"`)},
				"trace_replayBlockTransactions": {resp: covPollerResult(`[{"trace":[]}]`)},
			},
			ok:    true,
			calls: []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "all scalar placeholders report trace unavailable",
			header: covPollerBlock(9),
			answers: map[string]ans{
				"trace_block":                   {resp: covPollerResult(`"0x"`)},
				"debug_traceBlockByHash":        {resp: covPollerResult(`"0x0"`)},
				"trace_replayBlockTransactions": {resp: covPollerResult(`"0x"`)},
			},
			calls: []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"},
		},
		{
			name:   "block not found",
			header: covPollerResult(`null`),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, up, ctx := covPollerNew(t, "cov-probe-trace", func(method string, _ []interface{}) (*common.NormalizedResponse, error) {
				if method == "eth_getBlockByNumber" {
					return tc.header, nil
				}
				a, ok := tc.answers[method]
				require.True(t, ok, "unexpected call to %s", method)
				return a.resp, a.err
			})
			ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeTraceData, 9)
			require.NoError(t, err)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.unsupported, unsupported)
			for _, m := range []string{"trace_block", "debug_traceBlockByHash", "trace_replayBlockTransactions"} {
				want := 0
				for _, c := range tc.calls {
					if c == m {
						want = 1
					}
				}
				assert.Equal(t, want, up.callCount(m), m)
			}
		})
	}

	t.Run("negative block", func(t *testing.T) {
		p, up, ctx := covPollerNew(t, "cov-probe-trace-neg", covPollerBlocks(1, 1))
		ok, unsupported, err := p.checkProbe(ctx, common.EvmProbeTraceData, -1)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.False(t, unsupported)
		assert.Zero(t, up.callCount("eth_getBlockByNumber"))
	})
}
