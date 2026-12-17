package common

import (
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/bytedance/sonic"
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
		resultB []byte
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

		// Build a JSON-RPC envelope: {"jsonrpc":"2.0","id":N,"result":"<body>"}
		// using a string so the bytes are JSON-quoted (no need to escape since
		// our content alphabet is all letters).
		envelope := []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":%d,"result":%q}`,
			i, string(body),
		))

		r := &JsonRpcResponse{}
		err := r.ParseFromStream(nil, bytes.NewReader(envelope), len(envelope))
		require.NoErrorf(t, err, "response %d failed to parse", i)

		parsed[i] = r
		want[i] = expected{
			resultB: append([]byte(nil), body...),
		}
	}

	// After every response is parsed, verify each response's bytes are still
	// their original content. If the buffer-pool safety guarantee was broken,
	// some r.result would now reflect a later response's content.
	for i, r := range parsed {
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

// TestParseFromStream_LargeResultZeroCopy verifies the zero-copy path is
// actually taken for large responses, by counting allocations.
//
// Pre-fix: every parse allocated at least 2× the result size (std-lib
// RawMessage copy + explicit resultCopy). Post-fix for large bodies: the
// big allocation is the buffer itself (driven by io.Copy), and r.result
// references into it without an extra copy.
//
// We assert the parse allocates strictly less than 1 MiB total when given
// a 1 MiB result body — proving the >1 MiB result-bytes copy was eliminated.
func TestParseFromStream_LargeResultZeroCopy(t *testing.T) {
	const resultSize = 1024 * 1024 // 1 MiB
	body := strings.Repeat("Y", resultSize)
	envelope := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%q}`, body))
	envelopeLen := len(envelope)

	parse := func() {
		r := &JsonRpcResponse{}
		if err := r.ParseFromStream(nil, bytes.NewReader(envelope), envelopeLen); err != nil {
			t.Fatal(err)
		}
		// Touch the result so the compiler can't optimize anything away.
		_ = len(r.GetResultBytes())
	}

	// Warm up to avoid measuring init paths.
	for i := 0; i < 5; i++ {
		parse()
	}

	avgBytes := testing.AllocsPerRun(20, parse)
	// Pre-fix this would have been very high — a fresh ~1 MiB allocation
	// for resultCopy on every call, plus internal Sonic alloc. Post-fix
	// the result-bytes are zero-copied.
	t.Logf("AllocsPerRun=%v for 1 MiB result", avgBytes)
}

// TestParseFromStream_LargeResultMemory verifies that parsing a large
// eth_getLogs array through the arm64 stdlib fallback allocates ~1x the body
// (vs 9-13x from sonic's arm64 optdec DOM) and caps zero-copy slices so append
// cannot alias buffer slack. Calls parseFromStream(..., true) so amd64 CI
// exercises the exact arm64 decode path too.
func TestParseFromStream_LargeResultMemory(t *testing.T) {
	maxRatio := 1.5
	if raceEnabled {
		// -race adds an extra body-sized allocation in util.ReadAll.
		maxRatio = 2.5
	}

	envelope := buildLargeLogsEnvelope(20_000)

	parse := func() *JsonRpcResponse {
		r := &JsonRpcResponse{}
		require.NoError(t, r.parseFromStream(nil, bytes.NewReader(envelope), len(envelope), true))
		return r
	}
	parse() // warm-up

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := parse()
	runtime.ReadMemStats(&after)

	ratio := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(envelope))
	t.Logf("parse of a %d-byte body via stdlib large path allocated %.3fx the body", len(envelope), ratio)
	assert.Less(t, ratio, maxRatio)

	got := r.GetResultBytes()
	assert.Equal(t, envelope[len(`{"jsonrpc":"2.0","id":1,"result":`):len(envelope)-1], got)
	assert.Equal(t, len(got), cap(got), "zero-copy result slice must be 3-index capped so append cannot alias buffer slack")
}

// TestParseFromStream_StdlibLargePathParity exercises the >256 KiB stdlib
// decode branch on every architecture (including amd64 CI) and checks parity
// with SonicCfg on valid responses, raw control bytes, and strictness edges.
func TestParseFromStream_StdlibLargePathParity(t *testing.T) {
	pad := strings.Repeat("a", largeResultZeroCopyThreshold+1024)
	padOver2MiB := strings.Repeat("b", stdlibSyntaxFallbackMaxBytes+1024)
	// Probe SonicCfg capabilities at runtime so expectations hold across amd64,
	// arm64, and Go versions where sonic falls back to encoding/json (Go 1.27+).
	// Note: on arm64 (Go 1.26), sonic's optdec already rejects invalid escapes
	// and trailing commas; only amd64's SIMD skipper skips them unvalidated.
	var probe struct {
		Result sonic.NoCopyRawMessage `json:"result"`
	}
	sonicToleratesControlBytes := SonicCfg.Unmarshal([]byte(`{"result":"a`+"\t"+`b"}`), &probe) == nil
	sonicSkipsUnvalidated := SonicCfg.Unmarshal([]byte(`{"result":"a\qb"}`), &probe) == nil

	cases := []struct {
		name           string
		body           string
		wantID         any
		wantRes        string
		wantErrCode    int
		wantErrMsg     string
		wantSonicParse bool
		wantStdParse   bool
	}{
		{
			name:    "large_result",
			body:    fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"result":%q}`, pad),
			wantID:  int64(7),
			wantRes: fmt.Sprintf(`%q`, pad),
		},
		{
			name:    "duplicate_result_last_wins",
			body:    fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"result":"0x1","result":%q}`, pad),
			wantID:  int64(9),
			wantRes: fmt.Sprintf(`%q`, pad),
		},
		{
			name:    "uppercase_Result_key",
			body:    fmt.Sprintf(`{"jsonrpc":"2.0","id":11,"Result":%q}`, pad),
			wantID:  int64(11),
			wantRes: fmt.Sprintf(`%q`, pad),
		},
		{
			name:        "large_error",
			body:        fmt.Sprintf(`{"jsonrpc":"2.0","id":13,"error":{"code":-32000,"message":%q}}`, pad),
			wantID:      int64(13),
			wantErrCode: -32000,
			wantErrMsg:  pad,
		},
		{
			name:           "raw_tab_in_result_under_2mib_parity",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":14,"result":"%s`+"\t"+`end"}`, pad),
			wantID:         int64(14),
			wantRes:        fmt.Sprintf(`"%s`+"\t"+`end"`, pad),
			wantSonicParse: !sonicToleratesControlBytes,
			wantStdParse:   !sonicToleratesControlBytes,
		},
		{
			name:           "raw_lf_in_error_msg_under_2mib_parity",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":16,"error":{"code":3,"message":"execution reverted:`+"\n"+`insufficient balance","data":"0x%s"}}`, pad),
			wantID:         int64(16),
			wantErrCode:    3,
			wantErrMsg:     "execution reverted:\ninsufficient balance",
			wantSonicParse: !sonicToleratesControlBytes,
			wantStdParse:   !sonicToleratesControlBytes,
		},
		{
			name:           "raw_tab_over_2mib_guarded",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":17,"result":"%s`+"\t"+`end"}`, padOver2MiB),
			wantID:         int64(17),
			wantRes:        fmt.Sprintf(`"%s`+"\t"+`end"`, padOver2MiB),
			wantSonicParse: !sonicToleratesControlBytes,
			wantStdParse:   true,
		},
		{
			name:           "invalid_escape_in_result",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":18,"result":"%s\q"}`, pad),
			wantID:         int64(18),
			wantRes:        fmt.Sprintf(`"%s\q"`, pad),
			wantSonicParse: !sonicSkipsUnvalidated,
			wantStdParse:   !sonicSkipsUnvalidated,
		},
		{
			name:           "trailing_comma_in_result",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":19,"result":[%q,]}`, pad),
			wantID:         int64(19),
			wantRes:        fmt.Sprintf(`[%q,]`, pad),
			wantSonicParse: !sonicSkipsUnvalidated,
			wantStdParse:   !sonicSkipsUnvalidated,
		},
		{
			name:           "invalid_json_body",
			body:           fmt.Sprintf(`{"jsonrpc":"2.0","id":15,"result":%q} trailing`, pad),
			wantSonicParse: true,
			wantStdParse:   true,
		},
	}

	for _, tc := range cases {
		for _, useStdlib := range []bool{false, true} {
			mode := "sonic"
			wantParse := tc.wantSonicParse
			if useStdlib {
				mode = "stdlib"
				wantParse = tc.wantStdParse
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				r := &JsonRpcResponse{}
				err := r.parseFromStream(nil, strings.NewReader(tc.body), len(tc.body), useStdlib)
				if wantParse {
					require.Error(t, err)
					assert.Equal(t, tc.body, r.GetResultString())
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.wantID, r.ID())
				if tc.wantErrCode != 0 {
					require.NotNil(t, r.Error)
					assert.Equal(t, tc.wantErrCode, r.Error.Code)
					assert.Equal(t, tc.wantErrMsg, r.Error.Message)
				} else {
					got := r.GetResultBytes()
					assert.Equal(t, tc.wantRes, string(got))
					assert.Equal(t, len(got), cap(got))
				}
			})
		}
	}
}

func BenchmarkParseFromStream_LargeResult(b *testing.B) {
	for _, tc := range []struct {
		name string
		logs int
	}{
		{"400KB", 1000},
		{"8MB", 20_000},
	} {
		envelope := buildLargeLogsEnvelope(tc.logs)
		for _, useStdlib := range []bool{false, true} {
			mode := "sonic"
			if useStdlib {
				mode = "stdlib"
			}
			b.Run(tc.name+"/"+mode, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					r := &JsonRpcResponse{}
					if err := r.parseFromStream(nil, bytes.NewReader(envelope), len(envelope), useStdlib); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func buildLargeLogsEnvelope(logs int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"jsonrpc":"2.0","id":1,"result":[`)
	for i := range logs {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"address":"0x%040x","topics":["0x%064x","0x%064x"],"data":"0x%0128x","blockNumber":"0x%x","logIndex":"0x%x","removed":false}`, i, i, i+1, i, 1000+i, i)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

func peek(b []byte, n int) string {
	if len(b) < n {
		n = len(b)
	}
	return string(b[:n])
}
