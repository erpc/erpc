package evm

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseBlockRangeLimitFromError(t *testing.T) {
	t.Parallel()

	normalize := func(code int, msg string, data interface{}) error {
		r := &http.Response{StatusCode: 200, Header: http.Header{}}
		jrErr := common.NewErrJsonRpcExceptionExternal(code, msg, "")
		if data != nil {
			jrErr.Data = data
		}
		jr := common.MustNewJsonRpcResponse(1, nil, jrErr)
		return ExtractJsonRpcError(r, nil, jr, nil)
	}

	cases := []struct {
		name           string
		err            error
		attemptedRange int64
		wantLimit      int64
		wantOK         bool
	}{
		{
			name:           "chainstack fixture: narrow your filter explicit cap",
			err:            normalize(-32602, "query block range exceeds server limit, narrow your filter: 1000", nil),
			attemptedRange: 5000,
			wantLimit:      1000,
			wantOK:         true,
		},
		{
			name:           "filecoin fixture: block range exceeds maximum of N",
			err:            normalize(-32005, "block range exceeds maximum of 2880 (got 4999)", nil),
			attemptedRange: 5000,
			wantLimit:      2880,
			wantOK:         true,
		},
		{
			name:           "thirdweb fixture: maximum allowed number of requested blocks",
			err:            normalize(-32005, "Log response size exceeded. Maximum allowed number of requested blocks is 1000", nil),
			attemptedRange: 5000,
			wantLimit:      1000,
			wantOK:         true,
		},
		{
			name:           "alchemy fixture: dynamic density hint does NOT shrink block range cap",
			err:            normalize(-32602, "Log response size exceeded. You can make eth_getLogs requests with up to a 2K block range and no limit on the response size, or you can request any block range with a cap of 10K logs in the response. Based on your parameters, this block range should work: [0x1, 0x2]", nil),
			attemptedRange: 5000,
			wantLimit:      0,
			wantOK:         false,
		},
		{
			name:           "explicit block range exceeds numeric cap",
			err:            normalize(-32602, "block range exceeds 1000", nil),
			attemptedRange: 5000,
			wantLimit:      1000,
			wantOK:         true,
		},
		{
			name:           "explicit eth_getLogs limited with commas",
			err:            normalize(-32602, "eth_getLogs is limited to a 2,000 block range", nil),
			attemptedRange: 5000,
			wantLimit:      2000,
			wantOK:         true,
		},
		{
			name:           "explicit maximum N blocks distance",
			err:            normalize(-32602, "maximum 500 blocks distance allowed", nil),
			attemptedRange: 2000,
			wantLimit:      500,
			wantOK:         true,
		},
		{
			name:           "explicit plan range comparison in data",
			err:            normalize(-32602, "Invalid params", map[string]interface{}{"range": "the range 55074203 - 55124202 exceeds the range allowed for your plan (49999 > 2000)."}),
			attemptedRange: 50000,
			wantLimit:      2000,
			wantOK:         true,
		},
		{
			name:           "deterministic block range error without number halves attempted range",
			err:            normalize(-32602, "block range is too wide", nil),
			attemptedRange: 4000,
			wantLimit:      2000,
			wantOK:         true,
		},
		{
			name:           "log-density error does NOT shrink upstream block range cap",
			err:            normalize(-32005, "query returned more than 10000 results", nil),
			attemptedRange: 5000,
			wantLimit:      0,
			wantOK:         false,
		},
		{
			name:           "jsonrpsee response size cap does NOT shrink upstream block range cap",
			err:            normalize(-32008, "Response is too big", "Exceeded max limit of 167772160"),
			attemptedRange: 5000,
			wantLimit:      0,
			wantOK:         false,
		},
		{
			name:           "address/filter cardinality error does NOT shrink upstream block range cap",
			err:            normalize(-32602, "exceed max addresses or topics per search position", nil),
			attemptedRange: 5000,
			wantLimit:      0,
			wantOK:         false,
		},
		{
			name:           "single-block range never learns smaller limit",
			err:            normalize(-32602, "block range is too wide", nil),
			attemptedRange: 1,
			wantLimit:      0,
			wantOK:         false,
		},
		{
			name:           "parsed cap larger than attempted range falls back to half",
			err:            normalize(-32602, "block range exceeds 10000", nil),
			attemptedRange: 5000,
			wantLimit:      2500,
			wantOK:         true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.NotNil(t, tc.err, fmt.Sprintf("normalized error should not be nil for %s", tc.name))
			got, ok := parseBlockRangeLimitFromError(tc.err, tc.attemptedRange)
			assert.Equal(t, tc.wantOK, ok, "ok mismatch for err=%v", tc.err)
			assert.Equal(t, tc.wantLimit, got, "limit mismatch for err=%v", tc.err)
		})
	}
}
