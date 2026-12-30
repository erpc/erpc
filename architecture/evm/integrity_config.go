package evm

import (
	"strconv"
	"strings"

	"github.com/erpc/erpc/architecture/evm/integrity"
	"github.com/erpc/erpc/common"
)

// compileIntegritySettings turns a resolved integrity configuration into the
// engine's inputs: the level preset, narrowed/widened by per-check overrides,
// plus the per-finality ReorgPolicy. nil settings → no checks, default policy.
//
// This is the single bridge from the common config vocabulary to the integrity
// engine; it keeps the integrity package free of config types.
func compileIntegritySettings(s *common.IntegritySettings, chainId int64) (integrity.CheckSet, integrity.ReorgPolicy) {
	policy := integrity.DefaultReorgPolicy()
	if s == nil {
		return integrity.CheckSet{}, policy
	}

	// Normalize: level presets match exact lowercase names, and a non-matching
	// level silently enables zero checks (validation also rejects unknown ones).
	cs := integrity.CheckSetForLevel(integrity.Level(strings.ToLower(strings.TrimSpace(s.Level))))
	// Chain profile: drop checks that are protocol-invalid on this chain
	// (synthetic/system txs committed in roots but omitted from responses).
	// Applied before the operator's overrides, so an explicit enable wins.
	integrity.ApplyChainProfile(cs, chainId)
	for id, oc := range s.Checks {
		if oc != nil {
			applyCheckOverride(cs, id, oc)
		}
	}
	integrity.BindChainId(cs, chainId)

	if ib := s.InvalidBehavior; ib != nil {
		if b, ok := parseBehavior(ib.Finalized); ok {
			policy.Finalized = b
		}
		if b, ok := parseBehavior(ib.Unfinalized); ok {
			policy.Unfinalized = b
		}
	}
	return cs, policy
}

// applyCheckOverride mutates cs for one per-check override: enable/disable,
// parameters, and an optional per-check failure mode.
func applyCheckOverride(cs integrity.CheckSet, id string, oc *common.IntegrityCheckConfig) {
	switch {
	case oc.Enabled != nil && !*oc.Enabled:
		delete(cs, id) // explicit off wins, regardless of level
		return
	case oc.Enabled != nil && *oc.Enabled:
		cs.Enable(id, oc.Params) // turn on above the level (or override params)
	default:
		// No explicit enable flag: only act if the level already enabled it.
		if !cs.For(id).Enabled {
			return
		}
		if len(oc.Params) > 0 {
			cs.Enable(id, oc.Params)
		}
	}

	if b, ok := parseBehavior(oc.OnFailure); ok {
		cfg := cs[id]
		cfg.FailOverride = &b
		cs[id] = cfg
	}
}

// resolveIntegrity computes the effective CheckSet and ReorgPolicy for a request.
// The network's integrity config is the single source: its level/profiles plus
// the per-request header selector. With no config, nothing runs (opt-in).
func resolveIntegrity(n common.Network, dirs *common.RequestDirectives) (integrity.CheckSet, integrity.ReorgPolicy, bool, bool) {
	// Opt-in: with no integrity config, nothing runs.
	if n == nil || n.Config() == nil || n.Config().Integrity == nil {
		return nil, integrity.ReorgPolicy{}, false, false
	}
	selector := ""
	if dirs != nil {
		selector = dirs.IntegritySelector
	}
	var chainId int64
	if evm := n.Config().Evm; evm != nil {
		chainId = evm.ChainId
	}
	settings := resolveRequestSettings(n.Config().Integrity, selector)
	cs, policy := compileIntegritySettings(settings, chainId)
	observeOnly := settings != nil && settings.ObserveOnly != nil && *settings.ObserveOnly
	// Default TRUE: a violation hunts for a validated replacement unless the
	// operator explicitly opts out.
	autoCorrect := settings == nil || settings.AutoCorrectWhenPossible == nil || *settings.AutoCorrectWhenPossible
	return cs, policy, observeOnly, autoCorrect
}

// LogsGateOn reports whether the logs gate judges req's empty eth_getLogs
// answers (integrity.GetLogsEmptyGate): n's integrity config, with req's
// header selector, enables the check. Off, the gate sends nothing.
func LogsGateOn(n common.Network, req *common.NormalizedRequest) bool {
	cs, _, _, _ := resolveIntegrity(n, req.Directives())
	return cs.For(integrity.GetLogsEmptyGate).Enabled
}

// LogsGateDeprioritizeTags returns the configured comma-separated upstream tag
// patterns (integrity.checks.getLogsEmptyGate.params.deprioritizeTags) that
// logsProbe moves to the back of its peer list so cheaper peers corroborate
// empty eth_getLogs answers before expensive ones, while keeping tagged peers
// available as fallbacks if no cheaper peer holds the block or succeeds.
// Aligns its enabled predicate with LogsGateOn so deprioritization stays active
// whenever logsProbe runs (including observe/recordOnly modes). Returns nil
// when unset or getLogsEmptyGate is disabled.
func LogsGateDeprioritizeTags(n common.Network, req *common.NormalizedRequest) []string {
	return logsGateTagParam(n, req, "deprioritizeTags")
}

// LogsGateTrustTags returns the configured comma-separated upstream tag
// patterns (integrity.checks.getLogsEmptyGate.params.trustTags) whose explicit
// empty eth_getLogs (`[]`) answers logsGate trusts without firing logsProbe
// once the upstream's verified head holds the queried block on the current
// undisputed canonical spine (ChainTracker.HoldsCanonical). Intended only for
// backends whose log index commits atomically with block head advancement and
// rejects lagging reads with an error rather than returning empty `[]`.
// Do NOT tag load-balanced node pools whose replicas can trail the pool's
// reported head and answer false empty `[]`. Literal JSON null answers,
// number-only heads without a canonical hash vote, forked/reorged peers,
// disputed heights, and lagging upstreams are never trusted and still run
// logsProbe. Returns nil when unset or getLogsEmptyGate is disabled.
func LogsGateTrustTags(n common.Network, req *common.NormalizedRequest) []string {
	return logsGateTagParam(n, req, "trustTags")
}

func logsGateTagParam(n common.Network, req *common.NormalizedRequest, param string) []string {
	if n == nil {
		return nil
	}
	var dirs *common.RequestDirectives
	if req != nil {
		dirs = req.Directives()
	}
	cs, _, _, _ := resolveIntegrity(n, dirs)
	cfg := cs.For(integrity.GetLogsEmptyGate)
	if !cfg.Enabled || len(cfg.Params) == 0 {
		return nil
	}
	raw := strings.TrimSpace(cfg.Params[param])
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if tag := strings.TrimSpace(p); tag != "" {
			out = append(out, tag)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NullTxLookupOn reports whether req's transaction lookup takes a null from
// every routed upstream as its answer after a single parallel sweep: enabled
// by default for by-hash transaction lookups (EVM & SVM) unless RetryPending
// is requested or the operator explicitly disables integrity.checks.nullTxLookup.
func NullTxLookupOn(n common.Network, req *common.NormalizedRequest) bool {
	if !NullTxLookup(req) {
		return false
	}
	if req != nil {
		if dirs := req.Directives(); dirs != nil && dirs.RetryPending {
			return false
		}
	}
	if n != nil && n.Config() != nil && n.Config().Integrity != nil {
		selector := ""
		if req != nil {
			if dirs := req.Directives(); dirs != nil {
				selector = dirs.IntegritySelector
			}
		}
		if s := resolveRequestSettings(n.Config().Integrity, selector); s != nil {
			if oc := s.Checks[integrity.NullTxLookup]; oc != nil && oc.Enabled != nil && !*oc.Enabled {
				return false
			}
		}
	}
	return true
}

// NullTxLookupQuorum returns the configured null-corroboration quorum for
// integrity.checks.nullTxLookup (params.quorum, minimum 2) on mined receipt
// lookups (eth_getTransactionReceipt), or 0 when unset or disabled (sweep
// every unique canonical endpoint).
func NullTxLookupQuorum(n common.Network, req *common.NormalizedRequest) int {
	if n == nil || n.Config() == nil || n.Config().Integrity == nil {
		return 0
	}
	if req != nil {
		method, _ := req.Method()
		if method != "eth_getTransactionReceipt" {
			return 0
		}
	}
	selector := ""
	if req != nil {
		if dirs := req.Directives(); dirs != nil {
			selector = dirs.IntegritySelector
		}
	}
	s := resolveRequestSettings(n.Config().Integrity, selector)
	if s == nil {
		return 0
	}
	oc := s.Checks[integrity.NullTxLookup]
	if oc == nil || (oc.Enabled != nil && !*oc.Enabled) || strings.EqualFold(strings.TrimSpace(oc.OnFailure), "off") || len(oc.Params) == 0 {
		return 0
	}
	raw := strings.TrimSpace(oc.Params["quorum"])
	if raw == "" {
		return 0
	}
	q, err := strconv.Atoi(raw)
	if err != nil || q < 2 {
		return 0
	}
	return q
}

// trustUnverifiedEmptyBlockHeaders reports whether n's network-level integrity
// config explicitly opts into trusting pinned transactionsRoot + gasUsed on
// opaque-header chains where no header has verified (e.g. Flow EVM). Because
// TrustUnverifiedEmptyBlockHeaders lives on IntegrityConfig rather than
// IntegritySettings, per-request profiles cannot set it, so concurrent requests
// on the same network share one empty-block rule across multiplexing and cache.
func trustUnverifiedEmptyBlockHeaders(n common.Network) bool {
	if n == nil || n.Config() == nil || n.Config().Integrity == nil {
		return false
	}
	v := n.Config().Integrity.TrustUnverifiedEmptyBlockHeaders
	return v != nil && *v
}

// integrityReadsHistory reports whether a request on a network with cfg may
// run a check that reads the tracker's history (CheckSet.ReadsHistory): by
// the configured settings, or by a profile or level its header may select.
func integrityReadsHistory(cfg *common.IntegrityConfig, chainId int64) bool {
	if cfg == nil {
		return false
	}
	selectors := []string{""}
	switch strings.ToLower(strings.TrimSpace(cfg.HeaderMode)) {
	case common.IntegrityHeaderModeFull:
		selectors = append(selectors, string(integrity.LevelAuthoritative))
		fallthrough
	case common.IntegrityHeaderModeProfiles:
		for name := range cfg.Profiles {
			selectors = append(selectors, name)
		}
	}
	for _, sel := range selectors {
		if cs, _ := compileIntegritySettings(resolveRequestSettings(cfg, sel), chainId); cs.ReadsHistory() {
			return true
		}
	}
	return false
}

// resolveRequestSettings computes the effective settings for one request: the
// configured base, with the per-request header selector overlaid when headerMode
// permits. In profiles mode a request may only select a named profile; in full
// mode it may also set a level word; off ignores the selector.
func resolveRequestSettings(cfg *common.IntegrityConfig, selector string) *common.IntegritySettings {
	if cfg == nil {
		return nil
	}
	base := cfg.IntegritySettings.Copy()
	if base == nil {
		base = &common.IntegritySettings{}
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return base
	}
	switch strings.ToLower(strings.TrimSpace(cfg.HeaderMode)) {
	case common.IntegrityHeaderModeProfiles:
		overlaySettings(base, cfg.Profiles[selector])
	case common.IntegrityHeaderModeFull:
		if isIntegrityLevel(selector) {
			base.Level = strings.ToLower(selector)
		} else {
			overlaySettings(base, cfg.Profiles[selector])
		}
	}
	return base
}

// overlaySettings merges over's set (non-zero) fields onto base. Reused for both
// project⊕network precedence and applying a selected profile.
func overlaySettings(base, over *common.IntegritySettings) {
	if base == nil || over == nil {
		return
	}
	if over.Level != "" {
		base.Level = over.Level
	}
	if over.Budget != nil {
		base.Budget = over.Budget.Copy()
	}
	if over.InvalidBehavior != nil {
		base.InvalidBehavior = over.InvalidBehavior.Copy()
	}
	if over.AutoCorrectWhenPossible != nil {
		base.AutoCorrectWhenPossible = over.AutoCorrectWhenPossible
	}
	for id, c := range over.Checks {
		if base.Checks == nil {
			base.Checks = make(map[string]*common.IntegrityCheckConfig, len(over.Checks))
		}
		base.Checks[id] = common.MergeIntegrityCheckConfig(base.Checks[id], c)
	}
}

func isIntegrityLevel(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "off", "intrinsic", "corroborated", "authoritative":
		return true
	}
	return false
}

// parseBehavior maps the config/header vocabulary (recordOnly | hardReject |
// off — exactly these, validated loudly at load) to an engine Behavior.
// ok=false when the string is empty/unrecognized so callers keep their default.
func parseBehavior(s string) (integrity.Behavior, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "hardreject":
		return integrity.BehaviorError, true
	case "recordonly":
		return integrity.BehaviorRecord, true
	case "off":
		return integrity.BehaviorIgnore, true
	default:
		return integrity.BehaviorError, false
	}
}
