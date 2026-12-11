package simulator

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/erpc/erpc/common"
	"github.com/rs/zerolog"
	"gopkg.in/yaml.v3"
)

// Suite is one chaos file: the targets, traffic and starting upstream
// behaviour that its scenarios share. Every scenario runs once per target.
type Suite struct {
	Targets []Target `yaml:"targets"`
	// RPS is the mean request rate (Poisson arrivals).
	RPS     float64       `yaml:"rps"`
	Traffic []TrafficItem `yaml:"traffic"`
	// Upstreams sets every upstream's starting behaviour; later rules
	// override earlier ones for the upstreams they match.
	Upstreams []KnobRule `yaml:"upstreams"`
	Scenarios []Scenario `yaml:"scenarios"`
	// Seed draws every random fault schedule. 0 draws a fresh seed, which
	// the reports print; `-chaos-seed` replays one.
	Seed uint64 `yaml:"seed"`

	totalWeight int
}

// Scenario is a scripted fault story: timed phases that change how the
// synthetic upstreams behave. Each phase states the properties clients
// must keep seeing; the run reports every property it broke.
type Scenario struct {
	Name string `yaml:"name"`
	// Upstreams are starting rules applied after the suite's.
	Upstreams []KnobRule `yaml:"upstreams"`
	Phases    []Phase    `yaml:"phases"`
}

// Target is one real eRPC config to play the scenarios against, narrowed
// to one network. Two targets compare two deployments under the same
// faults.
type Target struct {
	Name string `yaml:"name"`
	// Config is the eRPC YAML to boot, relative to the suite file.
	Config string `yaml:"config"`
	Slice  `yaml:",inline"`
	// Roles name the upstream that plays a part in this config, so one
	// scenario reads the same across configs: a rule matching "@primary"
	// patches Roles["primary"].
	Roles map[string]string `yaml:"roles"`

	configYAML string
}

// TrafficItem is one request shape of the mix. In Params, "$head" and
// "$head-N" become the hub's chain head (minus N) as hex, and "$rand32"
// becomes 32 random bytes as hex (a fresh tx or block hash).
type TrafficItem struct {
	Method string `yaml:"method"`
	Params any    `yaml:"params"`
	Weight int    `yaml:"weight"`
}

// KnobRule patches every upstream whose id matches Match (eRPC wildcard
// syntax, or "@role" for a target's role). Set uses the
// UpstreamKnobPatch fields.
type KnobRule struct {
	Match string         `yaml:"match"`
	Set   map[string]any `yaml:"set"`
}

// Phase applies its rules, then drives traffic for Seconds. With Random it
// also plays a seeded fault schedule on top of its rules.
type Phase struct {
	Name    string        `yaml:"name"`
	Seconds int           `yaml:"seconds"`
	Set     []KnobRule    `yaml:"set"`
	Random  *RandomFaults `yaml:"random"`
	Expect  []Expectation `yaml:"expect"`
}

// Expectation is a property of the requests of one phase. Requests that
// started in the first AfterSeconds of the phase are left out, so the
// property judges the state eRPC settles into, not the reaction time.
type Expectation struct {
	Method       string   `yaml:"method"` // wildcard; empty means every method
	AfterSeconds int      `yaml:"afterSeconds"`
	MinSuccess   *float64 `yaml:"minSuccess"`
	MaxP50Ms     *float64 `yaml:"maxP50Ms"`
	MaxP99Ms     *float64 `yaml:"maxP99Ms"`
	MaxAttempts  *float64 `yaml:"maxAttempts"` // mean upstream calls per request that called one
	MaxRepeats   *float64 `yaml:"maxRepeats"`  // mean calls per such request to an upstream already asked
	MaxEmpty     *float64 `yaml:"maxEmpty"`    // share of successes with an empty result
	ForbidError  string   `yaml:"forbidError"` // no client error may contain it
}

// LoadSuite reads a chaos file and the eRPC config of each target.
func LoadSuite(path string) (*Suite, error) {
	b, err := os.ReadFile(path) // #nosec G304 — operator-supplied path by design
	if err != nil {
		return nil, err
	}
	var s Suite
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("chaos suite %s: %w", path, err)
	}
	for _, t := range s.Traffic {
		s.totalWeight += t.Weight
	}
	if s.RPS <= 0 || s.totalWeight <= 0 || len(s.Scenarios) == 0 || len(s.Targets) == 0 {
		return nil, fmt.Errorf("chaos suite %s: rps, traffic weights, scenarios and targets are required", path)
	}
	for _, sc := range s.Scenarios {
		if len(sc.Phases) == 0 {
			return nil, fmt.Errorf("chaos suite %s: scenario %s has no phases", path, sc.Name)
		}
	}
	if s.Seed == 0 {
		var b [8]byte
		_, _ = rand.Read(b[:])
		s.Seed = binary.BigEndian.Uint64(b[:]) >> 1 // fits YAML and JSON integers
	}
	for i := range s.Targets {
		t := &s.Targets[i]
		cfgPath := t.Config
		if !filepath.IsAbs(cfgPath) {
			cfgPath = filepath.Join(filepath.Dir(path), cfgPath)
		}
		cfg, err := os.ReadFile(cfgPath) // #nosec G304 — operator-supplied path by design
		if err != nil {
			return nil, fmt.Errorf("chaos suite %s target %s: %w", path, t.Name, err)
		}
		t.configYAML = string(cfg)
	}
	return &s, nil
}

// RunScenario boots eRPC from the target's config and plays the phases.
// When dumpPath is set, every request's full lifecycle (attempts, errors,
// selection trail) goes there as JSONL; see dump.go.
func (s *Suite) RunScenario(ctx context.Context, logger zerolog.Logger, sc *Scenario, t *Target, dumpPath string) (*ChaosReport, error) {
	var dumper *Dumper
	if dumpPath != "" {
		d, err := NewDumper(dumpPath)
		if err != nil {
			return nil, err
		}
		dumper = d
	}
	slice := t.Slice
	o, err := New(Options{Logger: logger, SeedYAML: t.configYAML, UpstreamHubBind: "127.0.0.1:0", Slice: &slice, Dumper: dumper})
	if err != nil {
		return nil, err
	}
	// The upstreams take their starting rules before eRPC boots, so the
	// bootstrap calls (chain id, first polls) see the healthy start and
	// not the UI's random default faults.
	_, idents, err := o.prepareConfig(o.currentYAML)
	if err != nil {
		return nil, err
	}
	o.syncUpstreamKnobs(idents)
	rep := &ChaosReport{Scenario: sc.Name, Target: t.Name, Network: t.Network, Seed: s.Seed, StartedAt: time.Now()}
	for _, k := range o.Hub().Snapshot() {
		rep.Upstreams = append(rep.Upstreams, k.ID)
	}
	sort.Strings(rep.Upstreams)
	if err := applyRules(o, t, append(slices.Clone(s.Upstreams), sc.Upstreams...), rep); err != nil {
		return nil, err
	}

	// The hub and eRPC stop only when their context ends, so cancel it
	// before Stop waits for them (deferred calls run last-in first-out).
	ctx, cancel := context.WithCancel(ctx)
	defer o.Stop()
	defer cancel()
	if err := o.Start(ctx); err != nil {
		return nil, err
	}

	var wg sync.WaitGroup
	samples := make([][]chaosSample, len(sc.Phases))
	schedules := make([][]FaultDraw, len(sc.Phases))
	var mu sync.Mutex
	for pi, ph := range sc.Phases {
		if err := applyRules(o, t, ph.Set, rep); err != nil {
			return nil, err
		}
		start := time.Now()
		end := start.Add(time.Duration(ph.Seconds) * time.Second)
		var waitFaults func() []FaultDraw
		if ph.Random != nil {
			if waitFaults, err = playRandomFaults(ctx, o, t, ph.Random, s.Seed, pi, ph.Seconds, start); err != nil {
				return nil, fmt.Errorf("scenario %s phase %s: %w", sc.Name, ph.Name, err)
			}
		}
		next := start
		for {
			// Poisson arrivals: exponential gaps with mean 1/RPS.
			next = next.Add(time.Duration(mrand.ExpFloat64() / s.RPS * float64(time.Second))) // #nosec G404 — simulation
			if next.After(end) {
				break
			}
			select {
			case <-ctx.Done():
				wg.Wait()
				return nil, ctx.Err()
			case <-time.After(time.Until(next)):
			}
			item := pickTraffic(s.Traffic, s.totalWeight)
			params, err := renderParams(item.Params, o.hub.hubHead.Load())
			if err != nil {
				wg.Wait()
				return nil, fmt.Errorf("scenario %s: params of %s: %w", sc.Name, item.Method, err)
			}
			offset := time.Since(start)
			wg.Add(1)
			go func(pi int, method string, params json.RawMessage, offset time.Duration) {
				defer wg.Done()
				ev := o.Execute(ctx, method, params)
				if ev == nil {
					return
				}
				s := sampleOf(ev, offset)
				mu.Lock()
				samples[pi] = append(samples[pi], s)
				mu.Unlock()
			}(pi, item.Method, params, offset)
		}
		time.Sleep(time.Until(end))
		if waitFaults != nil {
			schedules[pi] = waitFaults()
		}
	}
	wg.Wait()

	methods := make([]string, 0, len(s.Traffic))
	for _, t := range s.Traffic {
		if !slices.Contains(methods, t.Method) {
			methods = append(methods, t.Method)
		}
	}
	for pi, ph := range sc.Phases {
		pr := PhaseReport{Name: ph.Name, Seconds: ph.Seconds, Schedule: schedules[pi]}
		pr.Stats = append(pr.Stats, statsOf("*", samples[pi], 0))
		for _, m := range methods {
			pr.Stats = append(pr.Stats, statsOf(m, samples[pi], 0))
		}
		for _, ex := range ph.Expect {
			pr.Checks = append(pr.Checks, check(ex, samples[pi]))
		}
		rep.Phases = append(rep.Phases, pr)
	}
	return rep, nil
}

func applyRules(o *Orchestrator, t *Target, rules []KnobRule, rep *ChaosReport) error {
	for _, r := range rules {
		patch, err := decodePatch(r.Set)
		if err != nil {
			return fmt.Errorf("upstream rule %q: %w", r.Match, err)
		}
		ids, err := matchUpstreams(o, t, r.Match)
		if err != nil {
			return err
		}
		for _, id := range ids {
			o.UpdateUpstream(id, patch)
		}
		if len(ids) == 0 && !slices.Contains(rep.Unmatched, r.Match) {
			// A target without that vendor is expected; a typo shows here.
			rep.Unmatched = append(rep.Unmatched, r.Match)
		}
	}
	return nil
}

// decodePatch reads a rule's `set` map as an UpstreamKnobPatch, refusing
// unknown fields and error replies without an HTTP status, so a typo fails
// the run instead of injecting a different fault.
func decodePatch(set map[string]any) (UpstreamKnobPatch, error) {
	var patch UpstreamKnobPatch
	b, err := json.Marshal(set)
	if err != nil {
		return patch, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&patch); err != nil {
		return patch, err
	}
	var replies []SyntheticResponse
	if patch.Errors != nil {
		replies = append(replies, *patch.Errors...)
	}
	if patch.Methods != nil {
		for _, m := range *patch.Methods {
			replies = append(replies, m.Errors...)
		}
	}
	for _, r := range replies {
		if r.Status < 100 || r.Status > 599 {
			return patch, fmt.Errorf("error reply status %d: want an HTTP status, 100-599", r.Status)
		}
	}
	return patch, nil
}

// matchUpstreams returns the ids, sorted, of the upstreams a rule's match
// names: an eRPC wildcard, or "@role" for the target's role.
func matchUpstreams(o *Orchestrator, t *Target, match string) ([]string, error) {
	pattern := match
	if role, ok := strings.CutPrefix(pattern, "@"); ok {
		if pattern, ok = t.Roles[role]; !ok {
			return nil, fmt.Errorf("upstream rule %q: target %s has no role %q", match, t.Name, role)
		}
	}
	var ids []string
	for _, k := range o.Hub().Snapshot() {
		if ok, err := common.WildcardMatch(pattern, k.ID); err != nil {
			return nil, fmt.Errorf("upstream rule %q: %w", match, err)
		} else if ok {
			ids = append(ids, k.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func pickTraffic(items []TrafficItem, total int) TrafficItem {
	n := mrand.IntN(total) // #nosec G404 — simulation
	for _, t := range items {
		if n < t.Weight {
			return t
		}
		n -= t.Weight
	}
	return items[len(items)-1]
}

// renderParams expands the "$head", "$head-N" and "$rand32" tokens.
func renderParams(params any, head int64) (json.RawMessage, error) {
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch t := v.(type) {
		case string:
			switch {
			case t == "$rand32":
				b := make([]byte, 32)
				_, _ = rand.Read(b)
				return "0x" + hex.EncodeToString(b), nil
			case t == "$head":
				return fmt.Sprintf("0x%x", head), nil
			case strings.HasPrefix(t, "$head-"):
				n, err := strconv.ParseInt(strings.TrimPrefix(t, "$head-"), 10, 64)
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("0x%x", head-n), nil
			}
			return t, nil
		case []any:
			out := make([]any, len(t))
			for i, e := range t {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				out[i] = r
			}
			return out, nil
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, e := range t {
				r, err := walk(e)
				if err != nil {
					return nil, err
				}
				out[k] = r
			}
			return out, nil
		default:
			return v, nil
		}
	}
	v, err := walk(params)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return json.RawMessage(`[]`), nil
	}
	return json.Marshal(v)
}

// chaosSample is the client-visible result of one request.
type chaosSample struct {
	offset   time.Duration // since its phase started
	method   string
	ok       bool
	ms       float64
	attempts int // upstream calls actually sent
	repeats  int // calls to an upstream this request had already asked
	winner   string
	empty    bool // succeeded with null, [] or "0x"
	err      string
}

func sampleOf(ev *TraceEvent, offset time.Duration) chaosSample {
	s := chaosSample{offset: offset, method: ev.Method, ok: ev.Outcome != "fail", ms: ev.DurationMs, winner: ev.Winner}
	asked := make(map[string]bool, len(ev.Attempts))
	for _, a := range ev.Attempts {
		if a.Outcome != string(common.UpstreamOutcomeSkipped) && a.Outcome != string(common.UpstreamOutcomeBreakerOpen) {
			s.attempts++
			if asked[a.ID] {
				s.repeats++
			}
			asked[a.ID] = true
		}
	}
	if !s.ok {
		s.err = ev.RequestError
		if len(s.err) > 240 {
			s.err = s.err[:240] + "…"
		}
	} else {
		var body struct {
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(ev.ResponseBody), &body) == nil {
			switch strings.TrimSpace(string(body.Result)) {
			case "", "null", "[]", `"0x"`:
				s.empty = true
			}
		}
	}
	return s
}

// ChaosReport is the result of one scenario run against one target.
type ChaosReport struct {
	Scenario  string    `json:"scenario"`
	Target    string    `json:"target"`
	Network   string    `json:"network"`
	StartedAt time.Time `json:"startedAt"`
	Seed      uint64    `json:"seed"`
	Upstreams []string  `json:"upstreams"`
	// Unmatched lists knob rules that matched no upstream of this target.
	Unmatched []string      `json:"unmatched,omitempty"`
	Phases    []PhaseReport `json:"phases"`
}

// Failed counts the broken expectations.
func (r *ChaosReport) Failed() int {
	n := 0
	for _, p := range r.Phases {
		for _, c := range p.Checks {
			if !c.Pass {
				n++
			}
		}
	}
	return n
}

type PhaseReport struct {
	Name     string        `json:"name"`
	Seconds  int           `json:"seconds"`
	Schedule []FaultDraw   `json:"schedule,omitempty"`
	Stats    []MethodStats `json:"stats"`
	Checks   []CheckResult `json:"checks"`
}

type MethodStats struct {
	Method      string  `json:"method"`
	Requests    int     `json:"requests"`
	SuccessRate float64 `json:"successRate"`
	P50Ms       float64 `json:"p50Ms"`
	P90Ms       float64 `json:"p90Ms"`
	P99Ms       float64 `json:"p99Ms"`
	MaxMs       float64 `json:"maxMs"`
	// NoCallRate is the share answered with no upstream call: a multiplexed
	// follower, a cache hit, or an answer or refusal from eRPC itself.
	NoCallRate float64 `json:"noCallRate"`
	// Attempts and Repeats average over the requests that called an
	// upstream, so followers sharing a leader's call do not dilute them.
	Attempts  float64        `json:"attempts"`  // mean upstream calls per calling request
	Repeats   float64        `json:"repeats"`   // mean calls per calling request to an upstream already asked
	EmptyRate float64        `json:"emptyRate"` // share of successes with an empty result
	Winners   map[string]int `json:"winners"`   // upstream that served each success that called one
	Errors    map[string]int `json:"errors,omitempty"`
}

type CheckResult struct {
	Expectation
	Pass     bool        `json:"pass"`
	Observed MethodStats `json:"observed"`
	Why      []string    `json:"why,omitempty"`
}

func statsOf(method string, samples []chaosSample, after time.Duration) MethodStats {
	st := MethodStats{Method: method, Winners: map[string]int{}, Errors: map[string]int{}}
	var lat []float64
	ok, calling, attempts, repeats, empty := 0, 0, 0, 0, 0
	for _, s := range samples {
		if s.offset < after {
			continue
		}
		if method != "*" && method != "" {
			if m, err := common.WildcardMatch(method, s.method); err != nil || !m {
				continue
			}
		}
		st.Requests++
		lat = append(lat, s.ms)
		if s.attempts > 0 {
			calling++
			attempts += s.attempts
			repeats += s.repeats
		}
		if s.ok {
			ok++
			if s.winner != "" {
				st.Winners[s.winner]++
			}
			if s.empty {
				empty++
			}
		} else {
			st.Errors[s.err]++
		}
	}
	if st.Requests == 0 {
		return st
	}
	sort.Float64s(lat)
	st.SuccessRate = float64(ok) / float64(st.Requests)
	st.P50Ms = quantile(lat, 0.50)
	st.P90Ms = quantile(lat, 0.90)
	st.P99Ms = quantile(lat, 0.99)
	st.MaxMs = lat[len(lat)-1]
	st.NoCallRate = float64(st.Requests-calling) / float64(st.Requests)
	if calling > 0 {
		st.Attempts = float64(attempts) / float64(calling)
		st.Repeats = float64(repeats) / float64(calling)
	}
	if ok > 0 {
		st.EmptyRate = float64(empty) / float64(ok)
	}
	return st
}

func quantile(sorted []float64, q float64) float64 {
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	if i < 0 {
		i = 0
	}
	return math.Round(sorted[i]*10) / 10
}

func check(ex Expectation, samples []chaosSample) CheckResult {
	st := statsOf(ex.Method, samples, time.Duration(ex.AfterSeconds)*time.Second)
	c := CheckResult{Expectation: ex, Observed: st, Pass: true}
	fail := func(f string, a ...any) {
		c.Pass = false
		c.Why = append(c.Why, fmt.Sprintf(f, a...))
	}
	if st.Requests == 0 {
		fail("no requests matched")
		return c
	}
	if ex.MinSuccess != nil && st.SuccessRate < *ex.MinSuccess {
		fail("success %.4f < %.4f", st.SuccessRate, *ex.MinSuccess)
	}
	if ex.MaxP50Ms != nil && st.P50Ms > *ex.MaxP50Ms {
		fail("p50 %.0fms > %.0fms", st.P50Ms, *ex.MaxP50Ms)
	}
	if ex.MaxP99Ms != nil && st.P99Ms > *ex.MaxP99Ms {
		fail("p99 %.0fms > %.0fms", st.P99Ms, *ex.MaxP99Ms)
	}
	if ex.MaxAttempts != nil && st.Attempts > *ex.MaxAttempts {
		fail("attempts %.2f > %.2f", st.Attempts, *ex.MaxAttempts)
	}
	if ex.MaxRepeats != nil && st.Repeats > *ex.MaxRepeats {
		fail("repeat calls %.2f > %.2f", st.Repeats, *ex.MaxRepeats)
	}
	if ex.MaxEmpty != nil && st.EmptyRate > *ex.MaxEmpty {
		fail("empty results %.4f > %.4f", st.EmptyRate, *ex.MaxEmpty)
	}
	if ex.ForbidError != "" {
		n := 0
		for msg, cnt := range st.Errors {
			if strings.Contains(msg, ex.ForbidError) {
				n += cnt
			}
		}
		if n > 0 {
			fail("%d client errors contain %q", n, ex.ForbidError)
		}
	}
	return c
}

// Markdown renders the report for a person: one table per phase, then
// every expectation with its verdict.
func (r *ChaosReport) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s on %s (%s)\n\nUpstreams: %s\n\n", r.Scenario, r.Target, r.Network, strings.Join(r.Upstreams, ", "))
	if len(r.Unmatched) > 0 {
		fmt.Fprintf(&b, "Rules matching no upstream here: %s\n\n", strings.Join(r.Unmatched, ", "))
	}
	for _, p := range r.Phases {
		fmt.Fprintf(&b, "## %s (%ds)\n\n", p.Name, p.Seconds)
		if len(p.Schedule) > 0 {
			draws := make([]string, len(p.Schedule))
			for i, d := range p.Schedule {
				draws[i] = fmt.Sprintf("%ds %s fault %d", d.AtSec, d.Upstream, d.Fault)
			}
			fmt.Fprintf(&b, "Random faults, seed %d: %s\n\n", r.Seed, strings.Join(draws, "; "))
		}
		b.WriteString("| method | requests | success | empty | p50 ms | p99 ms | max ms | no upstream call | upstream calls/req | repeats/req | served by | top client error |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, s := range p.Stats {
			if s.Requests == 0 {
				continue
			}
			fmt.Fprintf(&b, "| %s | %d | %.2f%% | %.2f%% | %.0f | %.0f | %.0f | %.1f%% | %.2f | %.2f | %s | %s |\n",
				s.Method, s.Requests, s.SuccessRate*100, s.EmptyRate*100, s.P50Ms, s.P99Ms, s.MaxMs, s.NoCallRate*100, s.Attempts, s.Repeats, topShares(s.Winners, 3), topError(s.Errors))
		}
		for _, c := range p.Checks {
			verdict := "PASS"
			if !c.Pass {
				verdict = "FAIL: " + strings.Join(c.Why, "; ")
			}
			m := c.Method
			if m == "" {
				m = "*"
			}
			fmt.Fprintf(&b, "\n- `%s` after %ds: **%s**", m, c.AfterSeconds, verdict)
		}
		b.WriteString("\n\n")
	}
	return b.String()
}

func topShares(m map[string]int, n int) string {
	total := 0
	type kv struct {
		k string
		v int
	}
	var all []kv
	for k, v := range m {
		total += v
		all = append(all, kv{k, v})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v > all[j].v || (all[i].v == all[j].v && all[i].k < all[j].k) })
	var parts []string
	for i, e := range all {
		if i == n {
			break
		}
		parts = append(parts, fmt.Sprintf("%s %.0f%%", e.k, 100*float64(e.v)/float64(total)))
	}
	return strings.Join(parts, ", ")
}

func topError(m map[string]int) string {
	best, n := "", 0
	for k, v := range m {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d× %s", n, strings.ReplaceAll(best, "|", "/"))
}
