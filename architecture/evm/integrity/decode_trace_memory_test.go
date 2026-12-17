package integrity

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlockTraces_LargeStructLogsMemory verifies that decoding a multi-megabyte
// non-callTracer debug_traceBlockByNumber response (geth default structLogs)
// skips cleanly without triggering sonic's arm64 optdec DOM blowup.
func TestBlockTraces_LargeStructLogsMemory(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(`[{"txHash":"0x1234","result":{"gas":500000,"failed":false,"returnValue":"","structLogs":[`)
	const entry = `{"pc":123,"op":"PUSH1","gas":499997,"gasCost":3,"depth":1,"stack":["0x60","0x40","0x80","0x00"]}`
	for first := true; buf.Len() < 8*1024*1024; first = false {
		if !first {
			buf.WriteByte(',')
		}
		buf.WriteString(entry)
	}
	buf.WriteString(`]}}]`)
	raw := buf.Bytes()

	decode := func() {
		d := traceDecoded(raw, 1000)
		entries, ok := d.BlockTraces()
		assert.False(t, ok, "structLogs output must be skipped as non-callTracer")
		assert.Nil(t, entries)
	}
	decode() // warm-up

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	decode()
	runtime.ReadMemStats(&after)

	allocBytes := after.TotalAlloc - before.TotalAlloc
	t.Logf("BlockTraces skip of %d-byte structLogs payload allocated %d bytes on %s", len(raw), allocBytes, runtime.GOARCH)
	if runtime.GOARCH == "arm64" {
		// Before the central common.SonicCfg arm64 gate, this allocated >80 MiB (>10x).
		require.Less(t, allocBytes, uint64(2*1024*1024),
			"arm64 BlockTraces skip must not build a full Sonic DOM tree")
	}
}
