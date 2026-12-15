package common

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArm64SafeSonicAPI_DifferentialProperties runs seeded property-based
// differential tests comparing rawSonicCfg against arm64SafeSonicAPI across
// boundary sizes, JSON edge cases, target types, and malformed/adversarial
// inputs.
func TestArm64SafeSonicAPI_DifferentialProperties(t *testing.T) {
	safe := newArm64SafeSonicAPI(rawSonicCfg, true)
	raw := rawSonicCfg

	// Probe whether rawSonicCfg accepts raw control bytes (true on Go 1.26,
	// false on Go 1.27 compat fallback where sonic itself uses encoding/json).
	var ctrlProbe struct {
		S string `json:"s"`
	}
	sonicAcceptsRawCtrl := raw.Unmarshal([]byte(`{"s":"a`+"\t"+`b"}`), &ctrlProbe) == nil

	t.Run("exact_threshold_boundaries", func(t *testing.T) {
		type env struct {
			ID     json.RawMessage        `json:"id"`
			Result sonic.NoCopyRawMessage `json:"result"`
			Error  json.RawMessage        `json:"error"`
		}
		for _, targetLen := range []int{
			arm64LargeUnmarshalThreshold - 2,
			arm64LargeUnmarshalThreshold - 1,
			arm64LargeUnmarshalThreshold,
			arm64LargeUnmarshalThreshold + 1,
			arm64LargeUnmarshalThreshold + 2,
			stdlibSyntaxFallbackMaxBytes - 1,
			stdlibSyntaxFallbackMaxBytes,
			stdlibSyntaxFallbackMaxBytes + 1,
		} {
			prefix := `{"jsonrpc":"2.0","id":1,"result":"`
			suffix := `"}`
			padLen := targetLen - len(prefix) - len(suffix)
			require.Positive(t, padLen)
			payload := []byte(prefix + strings.Repeat("x", padLen) + suffix)
			require.Equal(t, targetLen, len(payload))

			beforeSum := sha256.Sum256(payload)
			var gotRaw, gotSafe env
			require.NoError(t, raw.Unmarshal(payload, &gotRaw), "raw failed at len=%d", targetLen)
			require.NoError(t, safe.Unmarshal(payload, &gotSafe), "safe failed at len=%d", targetLen)
			assert.Equal(t, beforeSum, sha256.Sum256(payload), "input mutated at len=%d", targetLen)
			assert.Equal(t, gotRaw.ID, gotSafe.ID)
			assert.Equal(t, []byte(gotRaw.Result), []byte(gotSafe.Result))
			assert.Equal(t, gotRaw.Error, gotSafe.Error)
		}
	})

	t.Run("random_valid_json_differential_equivalence", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(20261215, 1731))
		type propLog struct {
			Address string   `json:"address"`
			Topics  []string `json:"topics"`
			Data    string   `json:"data"`
			Removed bool     `json:"removed"`
			Extra   *string  `json:"extra"`
		}
		type propEnvelope struct {
			ID     json.RawMessage        `json:"id"`
			Result sonic.NoCopyRawMessage `json:"result"`
			Meta   map[string]any         `json:"meta"`
		}

		specialStrings := []string{
			"plain",
			`with "quotes" and \\backslash`,
			"unicode \u00e9 \u2603 \U0001f680",
			"escaped\\n\\t\\r\\u001f",
			"",
		}

		for iter := range 40 {
			// Alternate below and above 256 KiB threshold.
			minSize := 64 * 1024
			if iter%2 == 1 {
				minSize = arm64LargeUnmarshalThreshold + 4096 + rng.IntN(256*1024)
			}

			var logs []propLog
			approx := 0
			for approx < minSize {
				s := specialStrings[rng.IntN(len(specialStrings))]
				var extra *string
				if rng.IntN(3) == 0 {
					v := s
					extra = &v
				}
				var topics []string
				switch rng.IntN(3) {
				case 0:
					topics = nil // encodes as null
				case 1:
					topics = []string{} // encodes as []
				case 2:
					topics = []string{fmt.Sprintf("0x%064x", rng.Uint64()), s}
				}
				entry := propLog{
					Address: fmt.Sprintf("0x%040x", rng.Uint64()),
					Topics:  topics,
					Data:    strings.Repeat("ab", 512+rng.IntN(512)) + s,
					Removed: rng.IntN(2) == 0,
					Extra:   extra,
				}
				logs = append(logs, entry)
				approx += len(entry.Data) + 200
			}

			logsJSON, err := json.Marshal(logs)
			require.NoError(t, err)

			// 1. Differential check on typed slice decode ([]propLog).
			var rawLogs, safeLogs []propLog
			require.NoError(t, raw.Unmarshal(logsJSON, &rawLogs))
			require.NoError(t, safe.Unmarshal(logsJSON, &safeLogs))
			assert.Equal(t, rawLogs, safeLogs, "iter=%d len=%d []propLog mismatch", iter, len(logsJSON))

			// 2. Differential check on envelope with NoCopyRawMessage + map[string]any + duplicate/case keys.
			keyName := "result"
			if iter%5 == 0 {
				keyName = "Result"
			}
			dup := ""
			if iter%7 == 0 {
				dup = `"result":"0x0",`
			}
			envJSON := []byte(fmt.Sprintf(
				`{"id":%d,%s%q:%s,"meta":{"n":%d,"f":1.25e4,"b":true,"nil":null,"arr":[1,"two",false]}}`,
				iter, dup, keyName, string(logsJSON), rng.Int64N(1<<50),
			))
			var rawEnv, safeEnv propEnvelope
			require.NoError(t, raw.Unmarshal(envJSON, &rawEnv))
			require.NoError(t, safe.Unmarshal(envJSON, &safeEnv))
			assert.Equal(t, rawEnv.ID, safeEnv.ID)
			assert.Equal(t, []byte(rawEnv.Result), []byte(safeEnv.Result))
			assert.Equal(t, rawEnv.Meta, safeEnv.Meta)

			// 3. UnmarshalFromString parity.
			var safeStrEnv propEnvelope
			require.NoError(t, safe.UnmarshalFromString(string(envJSON), &safeStrEnv))
			assert.Equal(t, safeEnv.ID, safeStrEnv.ID)
			assert.Equal(t, []byte(safeEnv.Result), []byte(safeStrEnv.Result))
			assert.Equal(t, safeEnv.Meta, safeStrEnv.Meta)
		}
	})

	t.Run("adversarial_malformed_and_control_bytes", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(999, 42))
		padUnder2M := strings.Repeat("a", arm64LargeUnmarshalThreshold+1024)
		padOver2M := strings.Repeat("b", stdlibSyntaxFallbackMaxBytes+1024)

		// Truncated payloads at random cut points must error on both.
		base := []byte(fmt.Sprintf(`{"id":1,"values":[%q,%q]}`, padUnder2M, padUnder2M))
		for range 25 {
			cut := arm64LargeUnmarshalThreshold + 1 + rng.IntN(len(base)-arm64LargeUnmarshalThreshold-2)
			var dst map[string]any
			assert.Error(t, safe.Unmarshal(base[:cut], &dst), "truncated at %d should fail", cut)
		}

		// Control bytes <= 2 MiB keep exact parity with rawSonicCfg.
		for _, ctrl := range []string{"\t", "\n", "\r", "\x00"} {
			body := []byte(fmt.Sprintf(`{"id":5,"msg":"%s%send"}`, padUnder2M, ctrl))
			var rDst, sDst struct {
				ID  int    `json:"id"`
				Msg string `json:"msg"`
			}
			rErr := raw.Unmarshal(body, &rDst)
			sErr := safe.Unmarshal(body, &sDst)
			if sonicAcceptsRawCtrl {
				assert.Equal(t, rErr == nil, sErr == nil, "ctrl=%q parity", ctrl)
				if rErr == nil && sErr == nil {
					assert.Equal(t, rDst, sDst)
				}
			} else {
				assert.Error(t, sErr)
			}
		}

		// Control bytes > 2 MiB MUST NOT fall back to Sonic DOM blowup.
		overBody := []byte(fmt.Sprintf(`{"id":9,"msg":"%s`+"\t"+`end"}`, padOver2M))
		var dst struct {
			ID  int    `json:"id"`
			Msg string `json:"msg"`
		}
		runtime.GC()
		var m1, m2 runtime.MemStats
		runtime.ReadMemStats(&m1)
		err := safe.Unmarshal(overBody, &dst)
		runtime.ReadMemStats(&m2)
		require.Error(t, err)
		var synErr *json.SyntaxError
		assert.ErrorAs(t, err, &synErr)
		alloc := m2.TotalAlloc - m1.TotalAlloc
		assert.Less(t, float64(alloc)/float64(len(overBody)), 0.5,
			"over-2MiB syntax error must not trigger Sonic DOM allocation spike (allocated %d bytes)", alloc)
	})

	t.Run("null_vs_empty_slice_and_map_parity", func(t *testing.T) {
		pad := strings.Repeat("z", arm64LargeUnmarshalThreshold+512)
		body := []byte(fmt.Sprintf(`{"pad":%q,"nullSlice":null,"emptySlice":[],"nullMap":null,"emptyMap":{}}`, pad))
		type shapes struct {
			Pad        string            `json:"pad"`
			NullSlice  []string          `json:"nullSlice"`
			EmptySlice []string          `json:"emptySlice"`
			NullMap    map[string]string `json:"nullMap"`
			EmptyMap   map[string]string `json:"emptyMap"`
		}
		var rOut, sOut shapes
		require.NoError(t, raw.Unmarshal(body, &rOut))
		require.NoError(t, safe.Unmarshal(body, &sOut))
		assert.Equal(t, rOut.NullSlice == nil, sOut.NullSlice == nil, "nullSlice nilness parity")
		assert.Equal(t, rOut.EmptySlice == nil, sOut.EmptySlice == nil, "emptySlice nilness parity")
		assert.Equal(t, rOut.NullMap == nil, sOut.NullMap == nil, "nullMap nilness parity")
		assert.Equal(t, rOut.EmptyMap == nil, sOut.EmptyMap == nil, "emptyMap nilness parity")
		assert.Equal(t, rOut, sOut)
	})

	t.Run("deeply_nested_json_parity", func(t *testing.T) {
		const depth = 64
		var b bytes.Buffer
		for range depth {
			b.WriteString(`{"c":`)
		}
		fmt.Fprintf(&b, `%q`, strings.Repeat("d", arm64LargeUnmarshalThreshold+512))
		for range depth {
			b.WriteByte('}')
		}
		var rOut, sOut any
		require.NoError(t, raw.Unmarshal(b.Bytes(), &rOut))
		require.NoError(t, safe.Unmarshal(b.Bytes(), &sOut))
		assert.Equal(t, rOut, sOut)
	})
}
