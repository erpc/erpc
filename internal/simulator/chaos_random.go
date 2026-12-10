package simulator

import (
	"context"
	"fmt"
	mrand "math/rand/v2"
	"time"
)

// RandomFaults gives a phase a seeded fault schedule instead of a fixed
// fault. Every Every seconds it heals the upstreams it faulted and draws
// Count upstreams of Match, each with one fault from Faults. The schedule
// comes only from the suite seed and the phase's place in the scenario, so
// a run that broke an expectation replays its exact schedule with
// `-chaos-seed`; per-request latencies and outcomes stay random.
type RandomFaults struct {
	Every int    `yaml:"every"` // seconds between draws
	Match string `yaml:"match"` // upstreams that may fail: wildcard or "@role"
	Count int    `yaml:"count"` // upstreams failing at once; default 1
	// Faults are UpstreamKnobPatch fields, as a rule's `set`.
	Faults []map[string]any `yaml:"faults"`
}

// FaultDraw is one step of a played schedule: at AtSec, Upstream took
// Faults[Fault] of its phase.
type FaultDraw struct {
	AtSec    int    `json:"atSec"`
	Upstream string `json:"upstream"`
	Fault    int    `json:"fault"`
}

// drawSchedule picks the phase's whole schedule up front from the seed:
// same seed, same phase, same upstreams and faults, in the same order.
func (r *RandomFaults) drawSchedule(seed uint64, phase, seconds int, pool []string) [][]FaultDraw {
	rng := mrand.New(mrand.NewPCG(seed, uint64(phase))) // #nosec G404 — seeded simulation schedule
	count := min(max(r.Count, 1), len(pool))
	var steps [][]FaultDraw
	for at := 0; at < seconds; at += r.Every {
		perm := rng.Perm(len(pool))
		step := make([]FaultDraw, 0, count)
		for _, i := range perm[:count] {
			step = append(step, FaultDraw{AtSec: at, Upstream: pool[i], Fault: rng.IntN(len(r.Faults))})
		}
		steps = append(steps, step)
	}
	return steps
}

// playRandomFaults starts the phase's schedule from start. Each step heals
// the upstreams the step before faulted, then faults its own; at the end of
// the phase (or when ctx ends) every faulted upstream is healed. The
// returned wait blocks until then and gives the played draws.
func playRandomFaults(ctx context.Context, o *Orchestrator, t *Target, r *RandomFaults, seed uint64, phase, seconds int, start time.Time) (wait func() []FaultDraw, err error) {
	if r.Every <= 0 || len(r.Faults) == 0 {
		return nil, fmt.Errorf("random faults need every > 0 and at least one fault")
	}
	pool, err := matchUpstreams(o, t, r.Match)
	if err != nil {
		return nil, err
	}
	if len(pool) == 0 {
		return nil, fmt.Errorf("random faults: %q matches no upstream of %s", r.Match, t.Name)
	}
	faults := make([]UpstreamKnobPatch, len(r.Faults))
	for i, f := range r.Faults {
		if faults[i], err = decodePatch(f); err != nil {
			return nil, fmt.Errorf("random fault %d: %w", i, err)
		}
	}
	healthy := make(map[string]UpstreamKnobs, len(pool))
	for _, k := range o.Hub().Snapshot() {
		healthy[k.ID] = k
	}
	steps := r.drawSchedule(seed, phase, seconds, pool)
	end := start.Add(time.Duration(seconds) * time.Second)

	var played []FaultDraw
	done := make(chan struct{})
	go func() {
		defer close(done)
		var faulted []string
		heal := func() {
			for _, id := range faulted {
				o.UpdateUpstream(id, patchOf(healthy[id]))
			}
			faulted = faulted[:0]
		}
		defer heal()
		for _, step := range steps {
			if !sleepUntil(ctx, start.Add(time.Duration(step[0].AtSec)*time.Second)) {
				return
			}
			heal()
			for _, d := range step {
				o.UpdateUpstream(d.Upstream, faults[d.Fault])
				faulted = append(faulted, d.Upstream)
				played = append(played, d)
			}
		}
		sleepUntil(ctx, end)
	}()
	return func() []FaultDraw { <-done; return played }, nil
}

// sleepUntil waits for t; false when ctx ended first.
func sleepUntil(ctx context.Context, t time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Until(t)):
		return true
	}
}

// patchOf is a patch that sets every behaviour field to k's value.
func patchOf(k UpstreamKnobs) UpstreamKnobPatch {
	return UpstreamKnobPatch{
		BaseLatencyMs:        &k.BaseLatencyMs,
		JitterMs:             &k.JitterMs,
		ErrorRate:            &k.ErrorRate,
		TimeoutRate:          &k.TimeoutRate,
		ThrottleRate:         &k.ThrottleRate,
		BlockLag:             &k.BlockLag,
		BlockTimeMs:          &k.BlockTimeMs,
		Available:            &k.Available,
		DataAvailability:     &k.DataAvailability,
		InjectFailureUntilMs: &k.InjectFailureUntilMs,
		Methods:              &k.Methods,
		Errors:               &k.Errors,
	}
}
