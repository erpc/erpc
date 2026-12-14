package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/erpc/erpc/telemetry"
	"github.com/erpc/erpc/util"
)

// callGasCapCode is init code that returns gasleft() as one 32-byte word:
// GAS PUSH1 0 MSTORE PUSH1 32 PUSH1 0 RETURN. An eth_call with no "to" runs
// it as a contract creation, so the probe needs no deployed contract and no
// state override.
const callGasCapCode = "0x5a60005260206000f3"

// errCallGasCapAnswer marks a probe the node answered without the code's word.
var errCallGasCapAnswer = errors.New("gas cap probe answered")

const (
	// callGasCapProbeLow is far below the 50M cap geth ships with: its gas
	// left shows what the call itself costs on the upstream's chain.
	callGasCapProbeLow int64 = 10_000_000
	// callGasCapProbeHigh is above any cap a node sets.
	callGasCapProbeHigh int64 = 1 << 40
	// callGasCapProbeEvery is how long a measure stands: a provider changes
	// its cap only by configuration.
	callGasCapProbeEvery = time.Hour
	// callGasCapRetryAfter is how soon a failed probe runs again: a node
	// that was down or rate limited may answer a minute later.
	callGasCapRetryAfter   = time.Minute
	callGasCapProbeTimeout = 30 * time.Second
)

// CallGasCap is the most gas the upstream lets one eth_call use, as its last
// probe measured it; 0 while unknown. measuring is true until the first probe
// ends. A read that finds no probe started in the last callGasCapProbeEvery
// starts one in the background, so only an upstream asked about, for an
// eth_call that names its gas, is probed.
func (e *EvmStatePoller) CallGasCap() (uint64, bool) {
	if e.IsObjectNull() {
		return 0, false
	}
	now := time.Now().UnixNano()
	if at := e.callGasCapAt.Load(); now-at >= int64(callGasCapProbeEvery) && e.callGasCapAt.CompareAndSwap(at, now) {
		e.bg.Go(e.probeCallGasCap)
	}
	return e.callGasCap.Load(), !e.callGasCapProbed.Load()
}

// probeCallGasCap measures the cap with two runs of callGasCapCode. A node
// lowers a larger gas to its cap without an error, so the high run's gas left
// is the cap less the call's own cost, and the low run, under any cap, shows
// that cost. A failed run keeps the last measure (callGasCapProbeFailed): a
// node that refuses gas above its cap, as Monad does, stays unknown.
func (e *EvmStatePoller) probeCallGasCap() {
	defer e.callGasCapProbed.Store(true)
	if ok, _ := e.upstream.ShouldHandleMethod("eth_call"); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(e.appCtx, callGasCapProbeTimeout)
	defer cancel()
	low, err := e.callGasLeft(ctx, callGasCapProbeLow)
	if err != nil {
		e.callGasCapProbeFailed(err)
		return
	}
	high, err := e.callGasLeft(ctx, callGasCapProbeHigh)
	if err != nil {
		e.callGasCapProbeFailed(err)
		return
	}
	gasCap := high
	if high > low {
		gasCap += callGasCapProbeLow - low
	}
	e.callGasCap.Store(uint64(gasCap))
	e.stateMu.RLock()
	networkLabel := e.networkLabel
	e.stateMu.RUnlock()
	telemetry.MetricUpstreamCallGasCap.WithLabelValues(e.projectId, e.upstream.VendorName(), networkLabel, e.upstream.Id()).Set(float64(gasCap))
	e.logger.Debug().Int64("callGasCap", gasCap).Msg("measured eth_call gas cap")
}

// callGasCapProbeFailed keeps the next probe an hour away when the node
// answered, by refusing the gas or with a result other than the code's word:
// a probe a minute later gets the same answer. After any other failure (a
// timeout, a server error, a rate limit) it dates the probe back, so the next
// read of the cap after callGasCapRetryAfter probes again.
func (e *EvmStatePoller) callGasCapProbeFailed(err error) {
	e.logger.Debug().Err(err).Msg("eth_call gas cap probe failed")
	if errors.Is(err, errCallGasCapAnswer) || common.HasErrorCode(err,
		common.ErrCodeEndpointExecutionException,
		common.ErrCodeEndpointClientSideException,
		common.ErrCodeEndpointUnsupported,
	) {
		return
	}
	e.callGasCapAt.Store(time.Now().Add(callGasCapRetryAfter - callGasCapProbeEvery).UnixNano())
}

// callGasLeft is the gas left at the start of callGasCapCode run by an
// eth_call at latest that asks for gas. Only the code's own answer, one
// 32-byte word, counts: any other result did not run it.
func (e *EvmStatePoller) callGasLeft(ctx context.Context, gas int64) (int64, error) {
	pr := common.NewProbeRequest([]byte(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%d,"method":"eth_call","params":[{"data":"%s","gas":"0x%x"},"latest"]}`,
		util.RandomID(), callGasCapCode, gas,
	)))
	resp, err := e.upstream.Forward(ctx, pr, false, false)
	if resp != nil {
		defer resp.Release()
	}
	if err != nil {
		return 0, err
	}
	jrr, err := resp.JsonRpcResponse()
	if err != nil || jrr == nil {
		return 0, fmt.Errorf("no json-rpc response: %w", err)
	}
	if jrr.Error != nil {
		return 0, fmt.Errorf("%w %w", errCallGasCapAnswer, jrr.Error)
	}
	word := strings.Trim(string(jrr.GetResultBytes()), `"`)
	if len(word) != len("0x")+64 {
		return 0, fmt.Errorf("%w %s", errCallGasCapAnswer, word)
	}
	left, ok := parseHexQuantity(word)
	if !ok || left <= 0 || left > gas {
		return 0, fmt.Errorf("%w %s", errCallGasCapAnswer, word)
	}
	return left, nil
}

// CallGas is the largest gas limit named by an eth_call or eth_simulateV1
// request; 0 when the method is another or names none. For eth_call it reads
// params[0].gas; for eth_simulateV1 it reads every blockStateCalls[].calls[].gas
// and blockStateCalls[].blockOverrides.gasLimit.
func CallGas(ctx context.Context, req *common.NormalizedRequest) uint64 {
	method, _ := req.Method()
	if method != "eth_call" && method != "eth_simulateV1" {
		return 0
	}
	jrq, err := req.JsonRpcRequest(ctx)
	if err != nil || jrq == nil {
		return 0
	}
	jrq.RLock()
	defer jrq.RUnlock()
	if len(jrq.Params) == 0 {
		return 0
	}
	first, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		return 0
	}
	if method == "eth_call" {
		return mapHexGas(first, "gas")
	}
	blocks, ok := first["blockStateCalls"].([]interface{})
	if !ok {
		return 0
	}
	var maxGas uint64
	for _, b := range blocks {
		bm, ok := b.(map[string]interface{})
		if !ok {
			continue
		}
		if bo, ok := bm["blockOverrides"].(map[string]interface{}); ok {
			if g := mapHexGas(bo, "gasLimit"); g > maxGas {
				maxGas = g
			}
		}
		if calls, ok := bm["calls"].([]interface{}); ok {
			for _, c := range calls {
				if cm, ok := c.(map[string]interface{}); ok {
					if g := mapHexGas(cm, "gas"); g > maxGas {
						maxGas = g
					}
				}
			}
		}
	}
	return maxGas
}

// CapCallGas lowers any gas limit in jrq above cap to cap: params[0].gas for
// eth_call, and every blockStateCalls[].blockOverrides.gasLimit and
// blockStateCalls[].calls[].gas for eth_simulateV1. It clones only the
// containers along each modified path (replaceParamAtPath): the client's
// parsed params may be shared.
func CapCallGas(jrq *common.JsonRpcRequest, cap uint64) {
	if jrq == nil || cap == 0 {
		return
	}
	jrq.Lock()
	defer jrq.Unlock()
	if len(jrq.Params) == 0 {
		return
	}
	first, ok := jrq.Params[0].(map[string]interface{})
	if !ok {
		return
	}
	hexCap := fmt.Sprintf("0x%x", cap)
	params := jrq.Params
	changed := false
	switch jrq.Method {
	case "eth_call":
		if mapHexGas(first, "gas") > cap {
			if np, ok := replaceParamAtPath(params, []interface{}{0, "gas"}, hexCap); ok {
				params = np
				changed = true
			}
		}
	case "eth_simulateV1":
		blocks, ok := first["blockStateCalls"].([]interface{})
		if !ok {
			return
		}
		for i, b := range blocks {
			bm, ok := b.(map[string]interface{})
			if !ok {
				continue
			}
			if bo, ok := bm["blockOverrides"].(map[string]interface{}); ok && mapHexGas(bo, "gasLimit") > cap {
				if np, ok := replaceParamAtPath(params, []interface{}{0, "blockStateCalls", i, "blockOverrides", "gasLimit"}, hexCap); ok {
					params = np
					changed = true
				}
			}
			if calls, ok := bm["calls"].([]interface{}); ok {
				for j, c := range calls {
					if cm, ok := c.(map[string]interface{}); ok && mapHexGas(cm, "gas") > cap {
						if np, ok := replaceParamAtPath(params, []interface{}{0, "blockStateCalls", i, "calls", j, "gas"}, hexCap); ok {
							params = np
							changed = true
						}
					}
				}
			}
		}
	}
	if changed {
		jrq.Params = params
		jrq.InvalidateCacheHash()
	}
}

func mapHexGas(m map[string]interface{}, key string) uint64 {
	s, ok := m[key].(string)
	if !ok {
		return 0
	}
	gas, err := common.HexToUint64(s)
	if err != nil {
		return 0
	}
	return gas
}
