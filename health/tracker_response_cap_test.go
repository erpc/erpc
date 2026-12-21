package health

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
)

func TestTracker_RecordUpstreamFailure_IgnoresResponseTooLargeAndSharedLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lg := zerolog.Nop()
	tr := NewTracker(&lg, "proj", time.Minute)
	tr.Bootstrap(ctx)

	ups := common.NewFakeUpstream("ups-cap")
	u, _ := url.Parse("http://127.0.0.1:8545")

	tr.RecordUpstreamFailure(ups, "eth_getLogs", common.DataFinalityStateFinalized, common.NewErrEndpointResponseTooLarge(1024))
	tr.RecordUpstreamFailure(ups, "eth_getLogs", common.DataFinalityStateFinalized, common.NewErrEndpointTransportFailure(u, common.ErrSharedResponseLimitExceeded))

	tm := tr.GetUpstreamMethodMetrics(ups, "eth_getLogs", common.DataFinalityStateFinalized)
	assert.Equal(t, int64(0), tm.ErrorsTotal.Load(), "local maxResponseBytes caps must not penalize healthy upstreams")
}
