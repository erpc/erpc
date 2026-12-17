package common

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArm64SafeSonicAPI_DisabledReturnsBaseDirectly(t *testing.T) {
	api := newArm64SafeSonicAPI(rawSonicCfg, false)
	assert.Same(t, rawSonicCfg, api, "disabled arm64 gate must return rawSonicCfg directly with zero wrapper indirection")
}

func TestArm64SafeSonicAPI_ThresholdFallbackAndGuards(t *testing.T) {
	api := newArm64SafeSonicAPI(rawSonicCfg, true)
	pad := strings.Repeat("a", arm64LargeUnmarshalThreshold+1024)
	padOver2MiB := strings.Repeat("b", stdlibSyntaxFallbackMaxBytes+1024)

	var probe struct {
		Value string `json:"value"`
	}
	sonicToleratesControlBytes := rawSonicCfg.Unmarshal([]byte(`{"value":"a`+"\t"+`b"}`), &probe) == nil

	t.Run("small_payload_uses_sonic", func(t *testing.T) {
		var dst struct {
			ID     int    `json:"id"`
			Result string `json:"result"`
		}
		require.NoError(t, api.Unmarshal([]byte(`{"id":42,"result":"ok"}`), &dst))
		assert.Equal(t, 42, dst.ID)
		assert.Equal(t, "ok", dst.Result)
	})

	t.Run("large_payload_uses_stdlib_with_NoCopyRawMessage", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"id":7,"result":%q}`, pad))
		var dst struct {
			ID     int                    `json:"id"`
			Result sonic.NoCopyRawMessage `json:"result"`
		}
		require.NoError(t, api.Unmarshal(body, &dst))
		assert.Equal(t, 7, dst.ID)
		assert.Equal(t, fmt.Sprintf(`%q`, pad), string(dst.Result))
	})

	t.Run("large_string_unmarshal_matches_bytes", func(t *testing.T) {
		body := fmt.Sprintf(`{"code":-32000,"message":%q}`, pad)
		var dst struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		require.NoError(t, api.UnmarshalFromString(body, &dst))
		assert.Equal(t, -32000, dst.Code)
		assert.Equal(t, pad, dst.Message)
	})

	t.Run("raw_tab_under_2mib_falls_back_cleanly", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"id":14,"value":"%s`+"\t"+`end"}`, pad))
		var dst struct {
			ID    int    `json:"id"`
			Value string `json:"value"`
		}
		err := api.Unmarshal(body, &dst)
		if !sonicToleratesControlBytes {
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		assert.Equal(t, 14, dst.ID)
		assert.Equal(t, pad+"\tend", dst.Value)
	})

	t.Run("raw_tab_over_2mib_does_not_fallback_to_sonic", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"id":17,"value":"%s`+"\t"+`end"}`, padOver2MiB))
		var dst struct {
			ID    int    `json:"id"`
			Value string `json:"value"`
		}
		err := api.Unmarshal(body, &dst)
		require.Error(t, err)
		var synErr *json.SyntaxError
		assert.ErrorAs(t, err, &synErr)
	})

	t.Run("non_syntax_type_error_does_not_fallback", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"gas":500000,"pad":%q}`, pad))
		var dst struct {
			Gas string `json:"gas"`
		}
		err := api.Unmarshal(body, &dst)
		require.Error(t, err)
		var typeErr *json.UnmarshalTypeError
		assert.ErrorAs(t, err, &typeErr)
	})
}

func TestArm64SafeSonicAPI_LargeStructLogsSkipMemory(t *testing.T) {
	api := newArm64SafeSonicAPI(rawSonicCfg, true)
	payload := buildLargeStructLogsPayload(8 * 1024 * 1024)

	type callFrame struct {
		Type    string      `json:"type"`
		Gas     string      `json:"gas"`
		GasUsed string      `json:"gasUsed"`
		Calls   []callFrame `json:"calls"`
	}
	type traceEntry struct {
		TxHash string     `json:"txHash"`
		Result *callFrame `json:"result"`
	}

	decode := func() {
		var entries []traceEntry
		require.NoError(t, api.Unmarshal(payload, &entries))
		require.Len(t, entries, 1)
		assert.Empty(t, entries[0].Result.Type)
	}
	decode() // warm-up

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	decode()
	runtime.ReadMemStats(&after)

	allocBytes := after.TotalAlloc - before.TotalAlloc
	ratio := float64(allocBytes) / float64(len(payload))
	t.Logf("arm64Safe Unmarshal of %d-byte structLogs payload allocated %d bytes (%.4fx)", len(payload), allocBytes, ratio)
	// Sonic's arm64 optdec allocates ~10x+ here; stdlib skips ignored fields
	// with O(1) memory (<0.1x even under -race).
	maxRatio := 0.1
	if raceEnabled {
		maxRatio = 0.25
	}
	assert.Less(t, ratio, maxRatio)
}

func TestArm64SafeSonicAPI_ConcurrentSafety(t *testing.T) {
	api := newArm64SafeSonicAPI(rawSonicCfg, true)
	small := []byte(`{"id":1,"value":"small"}`)
	largePad := strings.Repeat("x", arm64LargeUnmarshalThreshold+512)
	large := []byte(fmt.Sprintf(`{"id":2,"value":%q}`, largePad))

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range 8 {
				var dst struct {
					ID    int    `json:"id"`
					Value string `json:"value"`
				}
				if (g+i)%2 == 0 {
					require.NoError(t, api.Unmarshal(small, &dst))
					assert.Equal(t, 1, dst.ID)
					assert.Equal(t, "small", dst.Value)
				} else {
					require.NoError(t, api.Unmarshal(large, &dst))
					assert.Equal(t, 2, dst.ID)
					assert.Equal(t, largePad, dst.Value)
				}
			}
		}(g)
	}
	wg.Wait()
}

func BenchmarkArm64SafeSonicAPI_StructLogs(b *testing.B) {
	payload := buildLargeStructLogsPayload(8 * 1024 * 1024)
	type callFrame struct {
		Type    string      `json:"type"`
		Gas     string      `json:"gas"`
		GasUsed string      `json:"gasUsed"`
		Calls   []callFrame `json:"calls"`
	}
	type traceEntry struct {
		TxHash string     `json:"txHash"`
		Result *callFrame `json:"result"`
	}

	for _, tc := range []struct {
		name string
		api  sonic.API
	}{
		{"rawSonic", rawSonicCfg},
		{"arm64Safe", newArm64SafeSonicAPI(rawSonicCfg, true)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			for b.Loop() {
				var entries []traceEntry
				if err := tc.api.Unmarshal(payload, &entries); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func buildLargeStructLogsPayload(targetBytes int) []byte {
	var buf bytes.Buffer
	buf.WriteString(`[{"txHash":"0x1234","result":{"gas":"0x7a120","failed":false,"returnValue":"","structLogs":[`)
	const entry = `{"pc":123,"op":"PUSH1","gas":499997,"gasCost":3,"depth":1,"stack":["0x60","0x40","0x80","0x00"]}`
	for first := true; buf.Len() < targetBytes; first = false {
		if !first {
			buf.WriteByte(',')
		}
		buf.WriteString(entry)
	}
	buf.WriteString(`]}}]`)
	return buf.Bytes()
}
