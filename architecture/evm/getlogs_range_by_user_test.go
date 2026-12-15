package evm

import (
	"context"
	"testing"

	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEffectiveGetLogsMaxAllowedRange(t *testing.T) {
	cfg := &common.EvmNetworkConfig{
		GetLogsMaxAllowedRange: 20_000,
		GetLogsMaxAllowedRangeByUser: map[string]int64{
			"public_key": 2_000,
			"public_*":   5_000,
			"tier_*":     10_000,
			"tier_free*": 1_000,
			"vip_user":   50_000,
		},
	}

	assert.Equal(t, int64(2_000), effectiveGetLogsMaxAllowedRange(cfg, "public_key"), "exact match beats wildcard")
	assert.Equal(t, int64(5_000), effectiveGetLogsMaxAllowedRange(cfg, "public_other"), "wildcard match overrides network default")
	assert.Equal(t, int64(1_000), effectiveGetLogsMaxAllowedRange(cfg, "tier_free_1"), "tightest positive wildcard wins deterministically")
	assert.Equal(t, int64(50_000), effectiveGetLogsMaxAllowedRange(cfg, "vip_user"), "exact match can also raise cap above default")
	assert.Equal(t, int64(20_000), effectiveGetLogsMaxAllowedRange(cfg, "paid_customer"), "unmatched user uses network default")
	assert.Equal(t, int64(20_000), effectiveGetLogsMaxAllowedRange(cfg, ""), "unauthenticated request uses network default")
}

func TestProjectAndNetworkPreForward_GetLogsMaxAllowedRangeByUser(t *testing.T) {
	ctx := context.Background()
	n := &queryTestNetwork{
		cfg: &common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{
				GetLogsMaxAllowedRange: 20_000,
				GetLogsMaxAllowedRangeByUser: map[string]int64{
					"public_key": 2_000,
				},
			},
		},
	}

	newReq := func(fromHex, toHex, userId string) *common.NormalizedRequest {
		rq := createTestRequest(map[string]interface{}{
			"fromBlock": fromHex,
			"toBlock":   toHex,
		})
		if userId != "" {
			rq.SetUser(&common.User{Id: userId})
		}
		return rq
	}

	t.Run("capped user is refused above per-user cap in project and network pre-forward", func(t *testing.T) {
		// 2,001 blocks (0x1..0x7d1) exceeds public_key's 2,000 cap.
		rq := newReq("0x1", "0x7d1", "public_key")
		handled, resp, err := projectPreForward_eth_getLogs(ctx, n, rq)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))

		handled, resp, err = networkPreForward_eth_getLogs(ctx, n, nil, rq)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
	})

	t.Run("capped user passes at exact per-user cap", func(t *testing.T) {
		// 2,000 blocks (0x1..0x7d0) fits public_key's 2,000 cap.
		rq := newReq("0x1", "0x7d0", "public_key")
		handled, resp, err := projectPreForward_eth_getLogs(ctx, n, rq)
		assert.False(t, handled)
		assert.Nil(t, resp)
		assert.NoError(t, err)
	})

	t.Run("other users keep network default 20k cap", func(t *testing.T) {
		// 10,000 blocks (0x1..0x2710) is well within default 20,000 cap.
		for _, uid := range []string{"paid_customer_prod", ""} {
			rq := newReq("0x1", "0x2710", uid)
			handled, resp, err := projectPreForward_eth_getLogs(ctx, n, rq)
			assert.False(t, handled, "user %q", uid)
			assert.Nil(t, resp)
			assert.NoError(t, err)
		}

		// 20,001 blocks (0x1..0x4e21) still fails network default cap for other users.
		rq := newReq("0x1", "0x4e21", "paid_customer_prod")
		handled, resp, err := projectPreForward_eth_getLogs(ctx, n, rq)
		assert.True(t, handled)
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.True(t, common.HasErrorCode(err, common.ErrCodeGetLogsExceededMaxAllowedRange))
	})
}
