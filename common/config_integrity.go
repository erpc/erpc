package common

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Integrity header-control modes (IntegrityConfig.HeaderMode).
const (
	// IntegrityHeaderModeOff ignores per-request integrity headers entirely.
	IntegrityHeaderModeOff = "off"
	// IntegrityHeaderModeProfiles lets a request select only a named profile.
	IntegrityHeaderModeProfiles = "profiles"
	// IntegrityHeaderModeFull lets a request set a level / per-check overrides.
	IntegrityHeaderModeFull = "full"
)

// IntegritySettings is the reusable body of an integrity configuration: the
// front-door level plus the axes (checks / budget) and the per-finality
// verdict. The top-level/per-network blocks and every named profile share this
// shape — only IntegrityConfig adds the header surface and profiles on top.
type IntegritySettings struct {
	// Level is the front-door preset: off | intrinsic | corroborated | authoritative.
	Level string `yaml:"level,omitempty" json:"level,omitempty"`
	// Checks overrides individual checks by their catalog id (enable/disable,
	// params, per-check failure mode).
	Checks map[string]*IntegrityCheckConfig `yaml:"checks,omitempty" json:"checks,omitempty"`
	// Budget caps the canonical force-fetches the authoritative tier issues.
	Budget *IntegrityBudgetConfig `yaml:"budget,omitempty" json:"budget,omitempty"`
	// AutoCorrectWhenPossible controls whether a violation triggers a hunt for a
	// validated replacement (retry/hedge against other upstreams) BEFORE the
	// InvalidBehavior verdict applies. Default TRUE (nil = true). The two knobs
	// are orthogonal on purpose:
	//
	//   autoCorrectWhenPossible | invalidBehavior | on violation
	//   ------------------------+-----------------+---------------------------------
	//   true                    | recordOnly      | seek replacement; serve it if one
	//                           |                 | validates; exhausted -> serve the
	//                           |                 | flagged ORIGINAL (never an error)
	//   true                    | hardReject      | seek replacement; exhausted -> error
	//   false                   | recordOnly      | serve original immediately + record
	//   false                   | hardReject      | fail immediately, no alternates
	AutoCorrectWhenPossible *bool `yaml:"autoCorrectWhenPossible,omitempty" json:"autoCorrectWhenPossible,omitempty"`
	// InvalidBehavior is the per-finality verdict for reorg-sensitive checks,
	// where invalid data is ambiguously a node bug or a reorg: recordOnly |
	// hardReject | off. Deterministic checks ignore it and always hardReject
	// (override per check via checks.<id>.onFailure).
	InvalidBehavior *IntegrityInvalidBehaviorConfig `yaml:"invalidBehavior,omitempty" json:"invalidBehavior,omitempty"`
	// ObserveOnly runs every enabled check but never lets a verdict touch the
	// response: violations that WOULD have been rejected are recorded with the
	// outcome "would_reject" and served anyway. This is the safe way to enable
	// integrity on a network for the first time — it reveals both bad upstream
	// data AND the module's own gaps on that chain at zero request risk, and
	// the would_reject rate is exactly the client-facing cost enforcement
	// would incur.
	//
	// It is ABSOLUTE and overrides everything else, including a per-check
	// onFailure: reject and invalidBehavior — so a future release adding a new
	// check cannot start rejecting on an observe-only network. Deterministic
	// checks are covered too, which invalidBehavior alone cannot do (they
	// ignore it by design).
	ObserveOnly *bool `yaml:"observeOnly,omitempty" json:"observeOnly,omitempty"`
	// StateProbe proves, per upstream, that the node actually holds the state
	// trie it claims: on each new followed block, probe every upstream with an
	// execution-context call (and eth_getProof where supported) verified
	// against the follower's verified header, and advance that upstream's
	// state-proven head only on success. The probes PUBLISH evidence, they
	// never route: proofs feed the state-proven telemetry, and a sustained
	// streak of wrong-height answers is recorded as upstream misbehavior on
	// the health tracker — the same ledger consensus disputes and integrity
	// rejects feed — for the selection policy to act on (e.g. the
	// misbehaviorRateAbove predicate); absence of proof has no effect at all,
	// and ObserveOnly suppresses the misbehavior recording like every other
	// integrity effect. These pinned probes require follow to be enabled
	// (the verified header is the trust anchor). Off by default. On, it also
	// runs, from the network's first client request, the "latest" tag-state
	// probe behind the tag-state gate, with or without follow; off, no probe
	// runs and that gate skips no upstream.
	StateProbe *IntegrityStateProbeConfig `yaml:"stateProbe,omitempty" json:"stateProbe,omitempty"`
	// Follow opens one integrity follow tap per chain tracker at the
	// network's first client request: it holds demand at its interval's
	// pace, so source polls run while clients are quiet, and it drives the
	// state prober on each new head. Off by default.
	Follow *IntegrityFollowConfig `yaml:"follow,omitempty" json:"follow,omitempty"`
	// MisbehaviorsDestination durably archives every integrity catch (reject or
	// soft-flag) as a JSONL record — same file/S3 destination shape as the
	// consensus policy's misbehaviorsDestination. Catches are rare, so the
	// volume is low; the archive is the forensic record metrics can't carry.
	MisbehaviorsDestination *MisbehaviorsDestinationConfig `yaml:"misbehaviorsDestination,omitempty" json:"misbehaviorsDestination,omitempty"`
}

// DefaultIntegrityFollowInterval is the follow tap's pace when its config
// sets none.
const DefaultIntegrityFollowInterval = time.Second

// IntegrityFollowConfig configures the integrity follow tap.
type IntegrityFollowConfig struct {
	// Enabled opens the follow tap for this network. Default false.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Interval is the pace the follow tap needs heads at (default 1s): while
	// it is a network's only newHeads demand, the tracker asks upstreams for
	// newer heads no more often than this.
	Interval Duration `yaml:"interval,omitempty" json:"interval" tstype:"Duration"`
}

// IntervalOrDefault is the follow tap's pace: Interval, else
// DefaultIntegrityFollowInterval. Nil-receiver safe.
func (c *IntegrityFollowConfig) IntervalOrDefault() time.Duration {
	if c == nil || c.Interval <= 0 {
		return DefaultIntegrityFollowInterval
	}
	return c.Interval.Duration()
}

// IntegrityStateProbeConfig configures the per-upstream state-trie probes.
type IntegrityStateProbeConfig struct {
	// Enabled turns the probes on. Default false.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Interval is the minimum time between probes of the same upstream
	// (default 2s) — a bound on probe cost, not a schedule; probes fire on
	// followed-block arrival.
	Interval Duration `yaml:"interval,omitempty" json:"interval" tstype:"Duration"`
}

func (c *IntegrityStateProbeConfig) IsEnabled() bool {
	return c != nil && c.Enabled != nil && *c.Enabled
}

func (c *IntegrityStateProbeConfig) Copy() *IntegrityStateProbeConfig {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Enabled != nil {
		v := *c.Enabled
		cp.Enabled = &v
	}
	return &cp
}

func (c *IntegrityFollowConfig) Copy() *IntegrityFollowConfig {
	if c == nil {
		return nil
	}
	cp := *c
	if c.Enabled != nil {
		v := *c.Enabled
		cp.Enabled = &v
	}
	return &cp
}

// IsEnabled reports whether the follow tap should run (nil config = off).
func (c *IntegrityFollowConfig) IsEnabled() bool {
	return c != nil && c.Enabled != nil && *c.Enabled
}

// IntegrityConfig is an IntegritySettings plus the per-request header-control
// surface and the named profiles a request may select. It lives at the project
// level (applies to all networks) and the network level (overrides).
type IntegrityConfig struct {
	IntegritySettings `yaml:",inline" json:",inline"`
	// HeaderMode controls whether/how per-request X-ERPC-Integrity headers may
	// adjust integrity: off | profiles | full. Defaults to off.
	HeaderMode string `yaml:"headerMode,omitempty" json:"headerMode,omitempty"`
	// Profiles are named settings an operator defines; a request may select one
	// by name via header when HeaderMode permits.
	Profiles map[string]*IntegritySettings `yaml:"profiles,omitempty" json:"profiles,omitempty"`
	// TrustUnverifiedEmptyBlockHeaders opts an opaque-header chain (where no
	// header format has reproduced any block hash, e.g. Flow EVM) into
	// accepting empty block-collection arrays (eth_getBlockReceipts,
	// debug_traceBlockByNumber, arbtrace_block) on pinned
	// transactionsRoot == EmptyTrieRoot and gasUsed == 0 alone. Lives on
	// IntegrityConfig (not IntegritySettings) so per-request profiles cannot
	// mix strict and lenient callers across multiplexing and cache; ignored
	// once any header on the network verifies. Default false.
	TrustUnverifiedEmptyBlockHeaders *bool `yaml:"trustUnverifiedEmptyBlockHeaders,omitempty" json:"trustUnverifiedEmptyBlockHeaders,omitempty"`
}

// IntegrityCheckConfig overrides a single check by its catalog id.
type IntegrityCheckConfig struct {
	// Enabled forces the check on/off; nil leaves the level's decision intact.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Params are check-specific knobs (e.g. bloom equality-vs-superset).
	Params map[string]string `yaml:"params,omitempty" json:"params,omitempty"`
	// OnFailure overrides this check's failure mode: recordOnly | hardReject.
	OnFailure string `yaml:"onFailure,omitempty" json:"onFailure,omitempty"`

	// parsedMinConfirmations caches the validated non-negative integer value of
	// Params["minConfirmations"] for the nullTxLookup check so hot-path reads
	// avoid per-request strconv.Atoi.
	parsedMinConfirmations int
	hasParsedMinConf       bool
}

func (c *IntegrityCheckConfig) parseNullTxMinConfirmations() (int, bool, error) {
	if c == nil || len(c.Params) == 0 {
		return 0, false, nil
	}
	raw, ok := c.Params["minConfirmations"]
	if !ok {
		return 0, false, nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 0 {
		return 0, true, fmt.Errorf("integrity.checks.nullTxLookup.params.minConfirmations '%s' is invalid, must be a non-negative integer (>= 0)", raw)
	}
	return v, true, nil
}

func (c *IntegrityCheckConfig) validateNullTxLookupParams() error {
	if c == nil {
		return nil
	}
	v, _, err := c.parseNullTxMinConfirmations()
	if err != nil {
		return err
	}
	c.parsedMinConfirmations = v
	c.hasParsedMinConf = true
	return nil
}

// NullTxMinConfirmations returns the parsed non-negative minConfirmations
// quorum for the nullTxLookup check (0 means wait for every routed upstream).
// Uses the value cached during Validate on the hot path; falls back to parsing
// Params only for unvalidated structs constructed directly in tests.
func (c *IntegrityCheckConfig) NullTxMinConfirmations() int {
	if c == nil {
		return 0
	}
	if c.hasParsedMinConf {
		return c.parsedMinConfirmations
	}
	v, ok, err := c.parseNullTxMinConfirmations()
	if err != nil || !ok || v <= 0 {
		return 0
	}
	return v
}

// IntegrityBudgetConfig caps the authoritative tier's canonical fetches.
type IntegrityBudgetConfig struct {
	MaxPerSecond  int `yaml:"maxPerSecond,omitempty" json:"maxPerSecond,omitempty"`
	MaxConcurrent int `yaml:"maxConcurrent,omitempty" json:"maxConcurrent,omitempty"`
}

// IntegrityInvalidBehaviorConfig is the per-finality verdict for reorg-sensitive
// checks: recordOnly | hardReject | off, split by whether the response's block
// is finalized. The verdict describes what happens when no valid answer is
// obtainable; whether a replacement is sought first is AutoCorrectWhenPossible.
type IntegrityInvalidBehaviorConfig struct {
	Finalized   string `yaml:"finalized,omitempty" json:"finalized,omitempty"`
	Unfinalized string `yaml:"unfinalized,omitempty" json:"unfinalized,omitempty"`
}

// MergeIntegrityConfig overlays over (e.g. a network block) onto base (e.g. the
// project block): set fields in over win; maps union with over winning per key.
// Either argument may be nil. The result is always a fresh deep copy, so callers
// may keep it without aliasing the inputs.
func MergeIntegrityConfig(base, over *IntegrityConfig) *IntegrityConfig {
	if base == nil {
		return over.Copy()
	}
	if over == nil {
		return base.Copy()
	}
	out := base.Copy()

	if over.Level != "" {
		out.Level = over.Level
	}
	if over.Budget != nil {
		out.Budget = over.Budget.Copy()
	}
	if over.InvalidBehavior != nil {
		out.InvalidBehavior = over.InvalidBehavior.Copy()
	}
	if over.Follow != nil {
		out.Follow = over.Follow
	}
	if over.StateProbe != nil {
		out.StateProbe = over.StateProbe
	}
	if over.ObserveOnly != nil {
		out.ObserveOnly = over.ObserveOnly
	}
	if over.AutoCorrectWhenPossible != nil {
		out.AutoCorrectWhenPossible = over.AutoCorrectWhenPossible
	}
	if over.MisbehaviorsDestination != nil {
		out.MisbehaviorsDestination = over.MisbehaviorsDestination
	}
	for id, c := range over.Checks {
		if out.Checks == nil {
			out.Checks = make(map[string]*IntegrityCheckConfig, len(over.Checks))
		}
		out.Checks[id] = c.Copy()
	}

	if over.HeaderMode != "" {
		out.HeaderMode = over.HeaderMode
	}
	if over.TrustUnverifiedEmptyBlockHeaders != nil {
		v := *over.TrustUnverifiedEmptyBlockHeaders
		out.TrustUnverifiedEmptyBlockHeaders = &v
	}
	for name, p := range over.Profiles {
		if out.Profiles == nil {
			out.Profiles = make(map[string]*IntegritySettings, len(over.Profiles))
		}
		out.Profiles[name] = p.Copy()
	}
	return out
}

// --- deep copies (match the per-sub-config Copy() convention in config.go) ---

func (c *IntegritySettings) Copy() *IntegritySettings {
	if c == nil {
		return nil
	}
	copied := &IntegritySettings{
		Level:                   c.Level,
		Budget:                  c.Budget.Copy(),
		InvalidBehavior:         c.InvalidBehavior.Copy(),
		ObserveOnly:             c.ObserveOnly,
		AutoCorrectWhenPossible: c.AutoCorrectWhenPossible,
		Follow:                  c.Follow.Copy(),
		StateProbe:              c.StateProbe.Copy(),
		// Shared, not deep-copied: destination configs are read-only after load.
		MisbehaviorsDestination: c.MisbehaviorsDestination,
	}
	if c.Checks != nil {
		copied.Checks = make(map[string]*IntegrityCheckConfig, len(c.Checks))
		for k, v := range c.Checks {
			copied.Checks[k] = v.Copy()
		}
	}
	return copied
}

func (c *IntegrityConfig) Copy() *IntegrityConfig {
	if c == nil {
		return nil
	}
	copied := &IntegrityConfig{HeaderMode: c.HeaderMode}
	if c.TrustUnverifiedEmptyBlockHeaders != nil {
		v := *c.TrustUnverifiedEmptyBlockHeaders
		copied.TrustUnverifiedEmptyBlockHeaders = &v
	}
	if s := c.IntegritySettings.Copy(); s != nil {
		copied.IntegritySettings = *s
	}
	if c.Profiles != nil {
		copied.Profiles = make(map[string]*IntegritySettings, len(c.Profiles))
		for k, v := range c.Profiles {
			copied.Profiles[k] = v.Copy()
		}
	}
	return copied
}

func (c *IntegrityCheckConfig) Copy() *IntegrityCheckConfig {
	if c == nil {
		return nil
	}
	copied := &IntegrityCheckConfig{
		OnFailure:              c.OnFailure,
		parsedMinConfirmations: c.parsedMinConfirmations,
		hasParsedMinConf:       c.hasParsedMinConf,
	}
	if c.Enabled != nil {
		e := *c.Enabled
		copied.Enabled = &e
	}
	if c.Params != nil {
		copied.Params = make(map[string]string, len(c.Params))
		for k, v := range c.Params {
			copied.Params[k] = v
		}
	}
	return copied
}

func (c *IntegrityBudgetConfig) Copy() *IntegrityBudgetConfig {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}

func (c *IntegrityInvalidBehaviorConfig) Copy() *IntegrityInvalidBehaviorConfig {
	if c == nil {
		return nil
	}
	cp := *c
	return &cp
}
