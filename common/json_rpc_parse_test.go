package common

import (
	"bytes"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseFromStream_BufferPoolSafety exercises the safety property the
// original `resultCopy` was guarding against:
//
//	The bytes underlying r.result must remain stable for as long as r is
//	reachable, even when sync.Pool buffer reuse may rewrite the original
//	read-buffer's backing array.
//
// We parse a series of responses (interleaving small and large bodies) and
// then verify that every parsed response still carries its original content.
// Pre-fix code passed because it copied everything; post-fix code passes
// because: (a) small responses are still copied out, (b) large responses
// retain the buffer (so it cannot be returned to the pool, and therefore no
// other caller can rewrite it).
//
// Concrete failure mode this test catches:
//   - If we accidentally return the buffer to the pool while r.result still
//     points into it, a subsequent ParseFromStream call will Reset() the
//     same buffer and overwrite the bytes — observable here as r.result
//     contents changing without anyone touching r.
func TestParseFromStream_BufferPoolSafety(t *testing.T) {
	const numResponses = 256
	const smallSize = 1024            // well below the 256 KiB threshold
	const largeSize = 1 * 1024 * 1024 // well above

	type expected struct {
		resultB  []byte
		errMsg   string
		parseErr error
		errText  string
	}

	parsed := make([]*JsonRpcResponse, numResponses)
	want := make([]expected, numResponses)

	for i := 0; i < numResponses; i++ {
		// Alternate small and large so the same pool sees mixed-size traffic.
		size := smallSize
		if i%3 == 0 {
			size = largeSize
		}
		// Distinct content per response so any cross-pollination is detectable.
		contentRune := byte('a' + (i % 26))
		body := bytes.Repeat([]byte{contentRune}, size)

		// Results, error objects and unparseable bodies, so every member
		// and the parse error are checked after the pool reuses buffers.
		var envelope []byte
		switch i % 4 {
		case 1:
			envelope = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"error":{"code":-32000,"message":%q}}`, i, string(body)))
		case 2:
			envelope = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%q} %c`, i, string(body), contentRune))
		default:
			envelope = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%q}`, i, string(body)))
		}

		r := &JsonRpcResponse{}
		err := r.ParseFromStream(nil, bytes.NewReader(envelope), len(envelope))
		parsed[i] = r
		switch i % 4 {
		case 1:
			require.NoErrorf(t, err, "response %d failed to parse", i)
			require.NotNilf(t, r.Error, "response %d has no error", i)
			want[i] = expected{errMsg: string(body)}
		case 2:
			require.Errorf(t, err, "response %d parsed trailing junk", i)
			want[i] = expected{parseErr: err, errText: err.Error()}
		default:
			require.NoErrorf(t, err, "response %d failed to parse", i)
			want[i] = expected{resultB: append([]byte(nil), body...)}
		}
	}

	// After every response is parsed, verify each response's bytes are still
	// their original content. If the buffer-pool safety guarantee was broken,
	// some r.result would now reflect a later response's content.
	for i, r := range parsed {
		switch i % 4 {
		case 1:
			assert.Equalf(t, want[i].errMsg, r.Error.Message, "response %d error message corrupted", i)
			assert.EqualValuesf(t, i, r.ID(), "response %d id corrupted", i)
			continue
		case 2:
			assert.Equalf(t, want[i].errText, want[i].parseErr.Error(), "response %d parse error corrupted", i)
			continue
		}
		gotResult := r.GetResultBytes()

		// r.result is the JSON-encoded result, which for our envelope is the
		// body string with surrounding quotes. Strip the quotes to compare.
		require.NotEmptyf(t, gotResult, "response %d has empty result", i)
		require.Equalf(t, byte('"'), gotResult[0], "response %d result missing leading quote", i)
		require.Equalf(t, byte('"'), gotResult[len(gotResult)-1], "response %d result missing trailing quote", i)
		gotBody := gotResult[1 : len(gotResult)-1]

		assert.Equalf(t, want[i].resultB, gotBody,
			"response %d result was corrupted (size=%d, head=%q, expected_head=%q)",
			i, len(gotBody), peek(gotBody, 8), peek(want[i].resultB, 8),
		)

		assert.EqualValuesf(t, i, r.ID(), "response %d id corrupted", i)
	}
}

// TestParseFromStream_ConcurrentBufferPoolSafety stresses the same safety
// property under concurrent parsing — sync.Pool can hand out a buffer to
// goroutine B while goroutine A still holds a slice into a previously-pooled
// instance. Verifies parses don't cross-contaminate.
func TestParseFromStream_ConcurrentBufferPoolSafety(t *testing.T) {
	const goroutines = 32
	const perGoroutine = 32

	var wg sync.WaitGroup
	wg.Add(goroutines)
	errCh := make(chan error, goroutines)

	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				// Mix of result sizes per goroutine, including some over the
				// 256 KiB threshold to exercise the zero-copy path.
				size := 4 * 1024
				if i%5 == 0 {
					size = 384 * 1024 // > threshold
				}
				marker := fmt.Sprintf("g%d-i%d-", g, i)
				body := marker + strings.Repeat("X", size-len(marker))
				envelope := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%q}`, g*1000+i, body))

				r := &JsonRpcResponse{}
				if err := r.ParseFromStream(nil, bytes.NewReader(envelope), len(envelope)); err != nil {
					errCh <- fmt.Errorf("g%d-i%d: parse error: %w", g, i, err)
					return
				}
				got := r.GetResultBytes()
				// Strip JSON quotes and verify the marker prefix is intact.
				if len(got) < 2+len(marker) {
					errCh <- fmt.Errorf("g%d-i%d: result too short: %d bytes", g, i, len(got))
					return
				}
				if !bytes.HasPrefix(got[1:], []byte(marker)) {
					errCh <- fmt.Errorf("g%d-i%d: marker corrupted, head=%q (expected %q)",
						g, i, peek(got[1:], len(marker)+8), marker)
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// A large result must cost about one copy of the body, whatever its shape.
// An eth_getLogs result is an array of small objects; decoding the envelope
// into a struct used to allocate 9-13x the body on arm64 while it skipped
// that array, so one large response could exhaust a pod's memory.
func TestParseFromStream_LargeResultMemory(t *testing.T) {
	maxRatio := 1.5
	if raceEnabled {
		// -race doubles util.ReadAll's allocation (~2.01x vs 1.01x), so relax
		// the bound instead of skipping — CI still catches an extra body copy.
		maxRatio = 2.5
	}
	const logs = 20_000
	var b bytes.Buffer
	b.WriteString(`{"jsonrpc":"2.0","id":1,"result":[`)
	for i := range logs {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"address":"0x%040x","topics":["0x%064x","0x%064x"],"data":"0x%0128x","blockNumber":"0x%x","logIndex":"0x%x","removed":false}`, i, i, i+1, i, 1000+i, i)
	}
	b.WriteString(`]}`)
	envelope := b.Bytes()

	parse := func() *JsonRpcResponse {
		r := &JsonRpcResponse{}
		require.NoError(t, r.ParseFromStream(nil, bytes.NewReader(envelope), len(envelope)))
		return r
	}
	parse() // warm-up: first-use init allocates

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := parse()
	runtime.ReadMemStats(&after)

	ratio := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(envelope))
	t.Logf("parse of a %d-byte body allocated %.3fx the body", len(envelope), ratio)
	assert.Less(t, ratio, maxRatio)
	got := r.GetResultBytes()
	assert.Equal(t, envelope[len(`{"jsonrpc":"2.0","id":1,"result":`):len(envelope)-1], got)
	assert.Equal(t, len(got), cap(got), "zero-copy result slice must be 3-index capped so append cannot alias buffer slack")
}

// TestScanJsonRpcObject_StdlibParity cross-checks the single-pass scanner
// against encoding/json.Valid and encoding/json.Unmarshal across RFC 8259
// edge cases (numbers, escapes, control bytes, nesting depth, key order,
// escaped keys, duplicate keys, trailing tokens).
func TestScanJsonRpcObject_StdlibParity(t *testing.T) {
	deepValid := `{"id":1,"result":` + strings.Repeat("[", 70) + `1` + strings.Repeat("]", 70) + `}`
	deepObjValid := `{"id":1,"result":` + strings.Repeat(`{"a":`, 70) + `1` + strings.Repeat(`}`, 70) + `}`
	validCases := []string{
		`{}`,
		" \t\r\n { \t\r\n } \t\r\n ",
		`{"jsonrpc":"2.0","id":1,"result":"0x1"}`,
		`{"jsonrpc":"2.0","result":{"a":[1,2,true,false,null,{}]},"id":"req-1"}`,
		`{"id":0,"result":-0}`,
		`{"id":-1234567890,"result":[0.0,-0.5,1e10,1E+10,1.25e-3]}`,
		`{"id":1,"result":"\"\\\/\b\f\n\r\t\u0041\u00ff\uD83D\uDE00"}`,
		`{"id":1,"result":"\\\u0041","extra":{"nested":[true,false,null]}}`,
		`{"i\u0064":7,"res\u0075lt":[1,2],"err\u006fr":{"code":-32000,"message":"boom"}}`,
		`{"id":1,"id":2,"result":"first","result":"second"}`,
		`{"id":null,"result":null,"error":null}`,
		deepValid,
		deepObjValid,
	}

	for _, body := range validCases {
		b := []byte(body)
		require.True(t, json.Valid(b), "stdlib should accept %s", body)

		idB, resB, errB, badPos := scanJsonRpcObject(b)
		require.Equal(t, -1, badPos, "scanner rejected valid JSON: %s", body)

		var std struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		require.NoError(t, json.Unmarshal(b, &std), body)
		assert.Equal(t, string(std.ID), string(idB), "id mismatch for %s", body)
		assert.Equal(t, string(std.Result), string(resB), "result mismatch for %s", body)
		assert.Equal(t, string(std.Error), string(errB), "error mismatch for %s", body)
	}

	invalidCases := []string{
		``,
		`   `,
		`null`,
		`true`,
		`false`,
		`123`,
		`"hello"`,
		`[]`,
		`[{"id":1}]`,
		`{`,
		`}`,
		`{"id":1`,
		`{"id":1,}`,
		`{"id":1,"result":[1,]}`,
		`{"id":1,"result":[1 2]}`,
		`{"id" 1}`,
		`{1:2}`,
		`{"id":1 "result":2}`,
		`{"id":1} trailing`,
		`{"id":1}{"id":2}`,
		`{"id":01}`,
		`{"id":-01}`,
		`{"id":+1}`,
		`{"id":.5}`,
		`{"id":1.}`,
		`{"id":1e}`,
		`{"id":1e+}`,
		`{"id":-}`,
		`{"id":1.2.3}`,
		`{"id":tru}`,
		`{"id":true1}`,
		`{"id":fals}`,
		`{"id":nul}`,
		`{"id":"unterminated}`,
		`{"id":"\q"}`,
		`{"id":"\x00"}`,
		`{"id":"\u12"}`,
		`{"id":"\u123g"}`,
		`{"id":"\"`,
		`{"id":1,"result":` + strings.Repeat("[", maxJsonNestingDepth) + `1` + strings.Repeat("]", maxJsonNestingDepth) + `}`,
	}

	for _, body := range invalidCases {
		b := []byte(body)
		_, _, _, badPos := scanJsonRpcObject(b)
		assert.GreaterOrEqual(t, badPos, 0, "scanner should reject %q", body)
		assert.LessOrEqual(t, badPos, len(b), "badPos out of bounds for %q", body)
	}

	// Raw control bytes (< 0x20) inside JSON strings are tolerated to match
	// SonicCfg (ValidateString: false) on both arm64 and amd64, e.g. upstream
	// nodes that embed unescaped newlines in revert messages.
	t.Run("raw control bytes inside strings", func(t *testing.T) {
		rawRevert := "{\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"code\":3,\"message\":\"execution reverted: line1\nline2\"}}"
		idB, _, errB, badPos := scanJsonRpcObject([]byte(rawRevert))
		require.Equal(t, -1, badPos)
		assert.Equal(t, "1", string(idB))
		assert.Equal(t, "{\"code\":3,\"message\":\"execution reverted: line1\nline2\"}", string(errB))

		r := &JsonRpcResponse{}
		require.NoError(t, r.ParseFromStream(nil, strings.NewReader(rawRevert), len(rawRevert)))
		require.NotNil(t, r.Error)
		assert.Contains(t, r.Error.Message, "execution reverted: line1\nline2")

		rawTab := "{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":\"a\tb\"}"
		r2 := &JsonRpcResponse{}
		require.NoError(t, r2.ParseFromStream(nil, strings.NewReader(rawTab), len(rawTab)))
		assert.Equal(t, "\"a\tb\"", r2.GetResultString())
	})

	// Exhaustively test every byte value 0x00..0xff in every SWAR lane 0..7
	// (plus a second word) to verify zero lane-borrow false negatives/positives.
	for lane := range 8 {
		for val := range 256 {
			c := byte(val)
			buf := make([]byte, 16)
			for k := range buf {
				buf[k] = 'a'
			}
			buf[lane] = c
			body := append([]byte(`{"id":1,"result":"`), buf...)
			body = append(body, '"', '}')
			_, resB, _, badPos := scanJsonRpcObject(body)
			if c == '"' || c == '\\' {
				// Unescaped quote closes early (trailing junk); unescaped '\' breaks escape.
				assert.GreaterOrEqual(t, badPos, 0, "lane=%d byte=0x%02x should fail", lane, c)
			} else {
				assert.Equal(t, -1, badPos, "lane=%d byte=0x%02x should pass", lane, c)
				assert.Equal(t, `"`+string(buf)+`"`, string(resB))
				assert.Equal(t, len(resB), cap(resB), "lane=%d byte=0x%02x must return 3-index slice", lane, c)
			}
		}
	}
}

func peek(b []byte, n int) string {
	if len(b) < n {
		n = len(b)
	}
	return string(b[:n])
}
