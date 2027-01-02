package evm

import (
	"testing"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompileIntegritySettings(t *testing.T) {
	tru, fls := true, false

	t.Run("nil → empty set + default policy", func(t *testing.T) {
		cs, p := compileIntegritySettings(nil, 0)
		assert.Empty(t, cs)
		assert.Equal(t, integrity.DefaultReorgPolicy(), p)
	})

	t.Run("level authoritative enables every tier", func(t *testing.T) {
		cs, _ := compileIntegritySettings(&common.IntegritySettings{Level: "authoritative"}, 0)
		assert.True(t, cs.For("indexMagnitude").Enabled)
		assert.True(t, cs.For("parentHashLinkage").Enabled)
		assert.True(t, cs.For("receiptVsBlock").Enabled)
	})

	t.Run("level intrinsic excludes higher tiers", func(t *testing.T) {
		cs, _ := compileIntegritySettings(&common.IntegritySettings{Level: "intrinsic"}, 0)
		assert.True(t, cs.For("indexMagnitude").Enabled)
		assert.False(t, cs.For("receiptVsBlock").Enabled)
	})

	t.Run("explicit disable overrides the level", func(t *testing.T) {
		cs, _ := compileIntegritySettings(&common.IntegritySettings{
			Level:  "authoritative",
			Checks: map[string]*common.IntegrityCheckConfig{"receiptVsBlock": {Enabled: &fls}},
		}, 0)
		assert.False(t, cs.For("receiptVsBlock").Enabled)
	})

	t.Run("explicit enable above the level with params", func(t *testing.T) {
		cs, _ := compileIntegritySettings(&common.IntegritySettings{
			Level: "intrinsic",
			Checks: map[string]*common.IntegrityCheckConfig{
				"receiptVsBlock": {Enabled: &tru, Params: map[string]string{"k": "v"}},
			},
		}, 0)
		assert.True(t, cs.For("receiptVsBlock").Enabled)
		assert.Equal(t, "v", cs.For("receiptVsBlock").Params["k"])
	})

	t.Run("invalidBehavior maps to the reorg policy", func(t *testing.T) {
		_, p := compileIntegritySettings(&common.IntegritySettings{
			Level:           "authoritative",
			InvalidBehavior: &common.IntegrityInvalidBehaviorConfig{Finalized: "hardReject", Unfinalized: "off"},
		}, 0)
		assert.Equal(t, integrity.BehaviorError, p.Finalized)
		assert.Equal(t, integrity.BehaviorIgnore, p.Unfinalized)
	})

	t.Run("per-check onFailure becomes a fail override", func(t *testing.T) {
		cs, _ := compileIntegritySettings(&common.IntegritySettings{
			Level:  "intrinsic",
			Checks: map[string]*common.IntegrityCheckConfig{"bloomMatch": {OnFailure: "recordOnly"}},
		}, 0)
		require.NotNil(t, cs.For("bloomMatch").FailOverride)
		assert.Equal(t, integrity.BehaviorRecord, *cs.For("bloomMatch").FailOverride)
	})
}

func TestResolveRequestSettings(t *testing.T) {
	base := common.IntegritySettings{Level: "intrinsic"}
	profiles := map[string]*common.IntegritySettings{"strict": {Level: "authoritative"}}
	cfgWith := func(mode string) *common.IntegrityConfig {
		return &common.IntegrityConfig{IntegritySettings: base, HeaderMode: mode, Profiles: profiles}
	}

	t.Run("nil config → nil", func(t *testing.T) {
		assert.Nil(t, resolveRequestSettings(nil, "strict"))
	})
	t.Run("empty selector → base unchanged", func(t *testing.T) {
		assert.Equal(t, "intrinsic", resolveRequestSettings(cfgWith("full"), "").Level)
	})
	t.Run("off mode ignores the selector", func(t *testing.T) {
		assert.Equal(t, "intrinsic", resolveRequestSettings(cfgWith("off"), "strict").Level)
		assert.Equal(t, "intrinsic", resolveRequestSettings(cfgWith(""), "strict").Level)
	})
	t.Run("profiles mode selects a named profile", func(t *testing.T) {
		assert.Equal(t, "authoritative", resolveRequestSettings(cfgWith("profiles"), "strict").Level)
	})
	t.Run("profiles mode rejects a bare level word (restricted)", func(t *testing.T) {
		assert.Equal(t, "intrinsic", resolveRequestSettings(cfgWith("profiles"), "authoritative").Level)
	})
	t.Run("profiles mode ignores an unknown profile", func(t *testing.T) {
		assert.Equal(t, "intrinsic", resolveRequestSettings(cfgWith("profiles"), "nope").Level)
	})
	t.Run("full mode accepts a level word", func(t *testing.T) {
		assert.Equal(t, "authoritative", resolveRequestSettings(cfgWith("full"), "authoritative").Level)
	})
	t.Run("full mode selects a profile by name", func(t *testing.T) {
		assert.Equal(t, "authoritative", resolveRequestSettings(cfgWith("full"), "strict").Level)
	})
}

func TestParseBehavior(t *testing.T) {
	cases := map[string]struct {
		want integrity.Behavior
		ok   bool
	}{
		"hardReject":    {integrity.BehaviorError, true},
		"recordOnly": {integrity.BehaviorRecord, true},
		"off":       {integrity.BehaviorIgnore, true},
		"":          {integrity.BehaviorError, false},
		"nonsense":  {integrity.BehaviorError, false},
	}
	for in, exp := range cases {
		got, ok := parseBehavior(in)
		assert.Equal(t, exp.ok, ok, in)
		if exp.ok {
			assert.Equal(t, exp.want, got, in)
		}
	}
}

// Chain profiles ship the production-learned quirk disables as defaults: on
// chains whose protocol commits synthetic/system txs into roots but omits
// them from responses, the root family is protocol-invalid and must not run.
func TestCompileIntegrity_ChainProfiles(t *testing.T) {
	authoritative := &common.IntegritySettings{Level: "authoritative"}

	t.Run("hyperevm drops the cryptographic recompute pair", func(t *testing.T) {
		cs, _ := compileIntegritySettings(authoritative, 999)
		for _, id := range []string{"transactionsRootRecompute", "receiptsRootRecompute"} {
			assert.False(t, cs.For(id).Enabled,
				"%s cannot work on hyperevm: system txs are committed in the roots but absent from the response", id)
		}
		// This used to be disabled here too, because HyperEVM's native/L1 system
		// txs carry a real-looking sender and non-zero gas and so read as
		// ordinary transactions, making an all-system block look inconsistent.
		// The phantom predicate now recognises their synthetic signature
		// (r=0x1, gasPrice=0), so the check works rather than being switched off.
		assert.True(t, cs.For("transactionsRootConsistency").Enabled,
			"the consistency check works on hyperevm now that its phantom shape is recognised")
		assert.True(t, cs.For("blockHashRecompute").Enabled, "unrelated checks stay on")
	})

	t.Run("polygon/arbitrum drop the recompute pair, keep consistency", func(t *testing.T) {
		for _, chain := range []int64{137, 42161} {
			cs, _ := compileIntegritySettings(authoritative, chain)
			assert.False(t, cs.For("transactionsRootRecompute").Enabled)
			assert.False(t, cs.For("receiptsRootRecompute").Enabled)
			assert.True(t, cs.For("transactionsRootConsistency").Enabled)
		}
	})

	t.Run("unknown chain untouched", func(t *testing.T) {
		cs, _ := compileIntegritySettings(authoritative, 8453)
		assert.True(t, cs.For("transactionsRootRecompute").Enabled)
	})

	t.Run("explicit operator enable wins over the profile", func(t *testing.T) {
		on := true
		cs, _ := compileIntegritySettings(&common.IntegritySettings{
			Level:  "authoritative",
			Checks: map[string]*common.IntegrityCheckConfig{"transactionsRootRecompute": {Enabled: &on}},
		}, 999)
		assert.True(t, cs.For("transactionsRootRecompute").Enabled)
	})

	t.Run("every profiled id is a real registered check", func(t *testing.T) {
		for _, chain := range []int64{999, 137, 42161} {
			for _, id := range integrity.ChainProfileDisables(chain) {
				cs := integrity.CheckSet{}.Enable(id, nil)
				assert.True(t, cs.For(id).Enabled)
				found := false
				for _, lvl := range []integrity.Level{"intrinsic", "corroborated", "authoritative"} {
					if integrity.CheckSetForLevel(lvl).For(id).Enabled {
						found = true
					}
				}
				assert.True(t, found, "profiled id %q must exist in some level", id)
			}
		}
	})
}

type integrityConfigTestNet struct {
	common.Network
	cfg *common.NetworkConfig
}

func (n *integrityConfigTestNet) Config() *common.NetworkConfig { return n.cfg }

func TestLogsGateDeprioritizeTags(t *testing.T) {
	tru, fls := true, false
	reqWithSelector := func(sel string) *common.NormalizedRequest {
		req := common.NewNormalizedRequest([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getLogs","params":[{"fromBlock":"0x1","toBlock":"0x1"}]}`))
		if sel != "" {
			req.SetDirectives(&common.RequestDirectives{IntegritySelector: sel})
		}
		return req
	}

	t.Run("nil network or nil integrity returns nil", func(t *testing.T) {
		assert.Nil(t, LogsGateDeprioritizeTags(nil, reqWithSelector("")))
		assert.Nil(t, LogsGateDeprioritizeTags(&integrityConfigTestNet{cfg: &common.NetworkConfig{}}, reqWithSelector("")))
		assert.Nil(t, LogsGateDeprioritizeTags(&integrityConfigTestNet{cfg: &common.NetworkConfig{}}, nil))
	})

	t.Run("explicit enable with comma-separated tags parses trimmed list", func(t *testing.T) {
		net := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{ChainId: 137},
			Integrity: &common.IntegrityConfig{
				IntegritySettings: common.IntegritySettings{
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Enabled: &tru,
							Params:  map[string]string{"deprioritizeTags": " tier:expensive , tier:fallback "},
						},
					},
				},
			},
		}}
		assert.Equal(t, []string{"tier:expensive", "tier:fallback"}, LogsGateDeprioritizeTags(net, reqWithSelector("")))
		assert.Equal(t, []string{"tier:expensive", "tier:fallback"}, LogsGateDeprioritizeTags(net, nil))
	})

	t.Run("level-enabled getLogsEmptyGate inherits deprioritizeTags without explicit enabled flag", func(t *testing.T) {
		net := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Evm: &common.EvmNetworkConfig{ChainId: 56},
			Integrity: &common.IntegrityConfig{
				IntegritySettings: common.IntegritySettings{
					Level: "corroborated",
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Params: map[string]string{"deprioritizeTags": "tier:expensive"},
						},
					},
				},
			},
		}}
		assert.Equal(t, []string{"tier:expensive"}, LogsGateDeprioritizeTags(net, reqWithSelector("")))
	})

	t.Run("disabled check returns nil while onFailure off stays aligned with LogsGateOn", func(t *testing.T) {
		disabledNet := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Integrity: &common.IntegrityConfig{
				IntegritySettings: common.IntegritySettings{
					Level: "corroborated",
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Enabled: &fls,
							Params:  map[string]string{"deprioritizeTags": "tier:expensive"},
						},
					},
				},
			},
		}}
		assert.False(t, LogsGateOn(disabledNet, reqWithSelector("")))
		assert.Nil(t, LogsGateDeprioritizeTags(disabledNet, reqWithSelector("")))

		// When LogsGateOn is true (even with onFailure: "off" or "recordOnly"),
		// logsProbe still runs and must keep honoring deprioritizeTags.
		offNet := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Integrity: &common.IntegrityConfig{
				IntegritySettings: common.IntegritySettings{
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Enabled:   &tru,
							OnFailure: "off",
							Params:    map[string]string{"deprioritizeTags": "tier:expensive"},
						},
					},
				},
			},
		}}
		assert.True(t, LogsGateOn(offNet, reqWithSelector("")))
		assert.Equal(t, []string{"tier:expensive"}, LogsGateDeprioritizeTags(offNet, reqWithSelector("")))
	})

	t.Run("honors overlapping project/network merges and profile overrides including explicit empty clear", func(t *testing.T) {
		// Overlapping merge: project enables getLogsEmptyGate; network adds deprioritizeTags without repeating enabled.
		projectEnableOnly := &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.GetLogsEmptyGate: {Enabled: &tru},
				},
			},
		}
		networkParamsOnly := &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.GetLogsEmptyGate: {Params: map[string]string{"deprioritizeTags": "tier:expensive"}},
				},
			},
			HeaderMode: "profiles",
			Profiles: map[string]*common.IntegritySettings{
				"strict": {
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Params: map[string]string{"deprioritizeTags": "tier:*"},
						},
					},
				},
				"clear": {
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Params: map[string]string{"deprioritizeTags": ""},
						},
					},
				},
				"noprobes": {
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {Enabled: &fls},
					},
				},
			},
		}
		merged := common.MergeIntegrityConfig(projectEnableOnly, networkParamsOnly)
		net := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Evm:       &common.EvmNetworkConfig{ChainId: 999},
			Integrity: merged,
		}}
		assert.True(t, LogsGateOn(net, reqWithSelector("")))
		assert.Equal(t, []string{"tier:expensive"}, LogsGateDeprioritizeTags(net, reqWithSelector("")))
		// Profile "strict" overrides params without repeating enabled: true — gate stays on.
		assert.True(t, LogsGateOn(net, reqWithSelector("strict")))
		assert.Equal(t, []string{"tier:*"}, LogsGateDeprioritizeTags(net, reqWithSelector("strict")))
		// Profile "clear" explicitly clears deprioritizeTags with "" while keeping gate enabled.
		assert.True(t, LogsGateOn(net, reqWithSelector("clear")))
		assert.Nil(t, LogsGateDeprioritizeTags(net, reqWithSelector("clear")))
		// Profile "noprobes" disables the gate completely.
		assert.False(t, LogsGateOn(net, reqWithSelector("noprobes")))
		assert.Nil(t, LogsGateDeprioritizeTags(net, reqWithSelector("noprobes")))
	})

	t.Run("trustTags parses, coexists with deprioritizeTags, merges across project/network/profile, and clears on empty string", func(t *testing.T) {
		projectCfg := &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{
				Checks: map[string]*common.IntegrityCheckConfig{
					integrity.GetLogsEmptyGate: {
						Enabled: &tru,
						Params: map[string]string{
							"deprioritizeTags": "tier:expensive",
							"trustTags":        " logs:atomic-with-head , tier:local ",
						},
					},
				},
			},
		}
		networkCfg := &common.IntegrityConfig{
			IntegritySettings: common.IntegritySettings{},
			HeaderMode:        "profiles",
			Profiles: map[string]*common.IntegritySettings{
				"strict": {
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {
							Params: map[string]string{"trustTags": ""},
						},
					},
				},
				"disabled": {
					Checks: map[string]*common.IntegrityCheckConfig{
						integrity.GetLogsEmptyGate: {Enabled: &fls},
					},
				},
			},
		}
		net := &integrityConfigTestNet{cfg: &common.NetworkConfig{
			Evm:       &common.EvmNetworkConfig{ChainId: 137},
			Integrity: common.MergeIntegrityConfig(projectCfg, networkCfg),
		}}
		assert.Equal(t, []string{"tier:expensive"}, LogsGateDeprioritizeTags(net, reqWithSelector("")))
		assert.Equal(t, []string{"logs:atomic-with-head", "tier:local"}, LogsGateTrustTags(net, reqWithSelector("")))
		// Profile "strict" clears trustTags without affecting deprioritizeTags.
		assert.Equal(t, []string{"tier:expensive"}, LogsGateDeprioritizeTags(net, reqWithSelector("strict")))
		assert.Nil(t, LogsGateTrustTags(net, reqWithSelector("strict")))
		// Profile "disabled" disables the gate and returns nil for both.
		assert.Nil(t, LogsGateTrustTags(net, reqWithSelector("disabled")))
		assert.Nil(t, LogsGateDeprioritizeTags(net, reqWithSelector("disabled")))
	})
}
