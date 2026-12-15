package common

import (
	"encoding/json"
	"errors"
	"reflect"
	"runtime"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/option"
	"github.com/rs/zerolog/log"
)

// arm64LargeUnmarshalThreshold mirrors largeResultZeroCopyThreshold (256 KiB).
// On arm64, sonic's optdec decoder parses the entire JSON payload into an
// in-memory DOM tree before decoding into the target value, amplifying memory
// 9-93x on large payloads (traces, eth_getLogs, receipts, WebSocket frames,
// batch replies). Routing >256 KiB unmarshals through stdlib encoding/json on
// arm64 eliminates that DOM spike uniformly for every SonicCfg caller while
// leaving amd64 and <=256 KiB arm64 hot paths on Sonic untouched.
const arm64LargeUnmarshalThreshold = largeResultZeroCopyThreshold

// stdlibSyntaxFallbackMaxBytes caps the payload size eligible to fall back from
// stdlib encoding/json to Sonic on a *json.SyntaxError (e.g. unescaped control
// bytes like raw \t or \n in vendor revert messages or logs). This preserves
// exact parity with Sonic for <=2 MiB payloads across both v1 and jsonv2 stdlib
// backends while preventing multi-megabyte payloads from triggering sonic's
// arm64 DOM allocation spike.
const stdlibSyntaxFallbackMaxBytes = 2 * 1024 * 1024

var (
	rawSonicCfg sonic.API
	SonicCfg    sonic.API
)

type arm64SafeSonicAPI struct {
	sonic.API
	useStdlibForLarge bool
}

func newArm64SafeSonicAPI(base sonic.API, useStdlibForLarge bool) sonic.API {
	if !useStdlibForLarge {
		return base
	}
	return &arm64SafeSonicAPI{
		API:               base,
		useStdlibForLarge: true,
	}
}

func (a *arm64SafeSonicAPI) Unmarshal(data []byte, v interface{}) error {
	if !a.useStdlibForLarge || len(data) <= arm64LargeUnmarshalThreshold {
		return a.API.Unmarshal(data, v)
	}
	err := json.Unmarshal(data, v)
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		if len(data) <= stdlibSyntaxFallbackMaxBytes {
			// Reset v before falling back so streaming stdlib backends
			// (e.g. GOEXPERIMENT=jsonv2) cannot leave partial writes behind.
			zeroPointerTarget(v)
			return a.API.Unmarshal(data, v)
		}
		log.Warn().
			Int("bodyBytes", len(data)).
			Int64("offset", synErr.Offset).
			Msg("arm64 stdlib json parse syntax error above 2 MiB fallback cap")
	}
	return err
}

func (a *arm64SafeSonicAPI) UnmarshalFromString(str string, v interface{}) error {
	if !a.useStdlibForLarge || len(str) <= arm64LargeUnmarshalThreshold {
		return a.API.UnmarshalFromString(str, v)
	}
	return a.Unmarshal([]byte(str), v)
}

func zeroPointerTarget(v interface{}) {
	if v == nil {
		return
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr && !rv.IsNil() && rv.Elem().CanSet() {
		rv.Elem().SetZero()
	}
}

func init() {
	err := sonic.Pretouch(
		reflect.TypeOf(NormalizedResponse{}),
		option.WithCompileMaxInlineDepth(1),
	)
	if err != nil {
		panic(err)
	}
	err = sonic.Pretouch(
		reflect.TypeOf(JsonRpcResponse{}),
		option.WithCompileMaxInlineDepth(1),
	)
	if err != nil {
		panic(err)
	}
	err = sonic.Pretouch(
		reflect.TypeOf(JsonRpcRequest{}),
		option.WithCompileMaxInlineDepth(1),
	)
	if err != nil {
		panic(err)
	}
	err = sonic.Pretouch(
		reflect.TypeOf(NormalizedRequest{}),
		option.WithCompileMaxInlineDepth(1),
	)
	if err != nil {
		panic(err)
	}
	err = sonic.Pretouch(
		reflect.TypeOf(BaseError{}),
		option.WithCompileMaxInlineDepth(1),
	)
	if err != nil {
		panic(err)
	}
	rawSonicCfg = sonic.Config{
		CopyString:              false,
		NoNullSliceOrMap:        true,
		NoQuoteTextMarshaler:    true,
		NoValidateJSONMarshaler: true,
		NoValidateJSONSkip:      true,
		EscapeHTML:              false,
		SortMapKeys:             false,
		CompactMarshaler:        true,
		ValidateString:          false,
	}.Froze()
	SonicCfg = newArm64SafeSonicAPI(rawSonicCfg, runtime.GOARCH == "arm64")
}
