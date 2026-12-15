(upstreams, ctx) => {
  const base = upstreams
    .removeCordoned()
    // Errors: drop upstreams that are clearly broken, gated on
    // samplesAbove(10) so a single failed call can't evict a fresh-pod
    // upstream. Thresholds are loose — failsafe (retry/hedge/consensus)
    // already absorbs occasional failures.
    .excludeIf(all(samplesAbove(10), errorRateAbove(0.7)))
    // Latency: only exclude when the upstream is BOTH absolutely slow
    // AND consistently slower than peers across most of what it
    // serves. Two-stage check:
    //
    //   1. `latencyAbove(3000)` — absolute-latency floor. Drops the
    //      deviation predicate entirely for upstreams below 3s p70.
    //      Sub-3s upstreams stay in rotation regardless of how they
    //      compare to a faster peer; `sortByScore(PREFER_FASTEST)` puts
    //      them later in the ordered list and hedge catches the slack
    //      on the request path. The 3s threshold is the "user-visible
    //      pain" boundary — anything below is recoverable via hedge,
    //      anything above starts hitting tail-latency SLOs.
    //
    //   2. `latencyDeviationAbove(3, majority)` — only AFTER passing
    //      the absolute floor, also check the upstream is consistently
    //      slower than peers. `mode: 'majority'` (more than half of the
    //      per-method comparisons exceed 3×) keeps the predicate robust
    //      against per-tick spikes on a single rare method that
    //      would otherwise push a geomean over the threshold.
    //
    // Outer `latencyAbove(10_000)` is the catastrophic safety net
    // (>10s absolute, unconditional exclusion regardless of peers or
    // sample count).
    //
    // Outer `samplesAbove(20)` gates on aggregate counts so the
    // predicate doesn't even run on cold-start pods.
    .excludeIf(any(all(samplesAbove(20), latencyAbove(3000), latencyDeviationAbove(3, { mode: 'majority' })), latencyAbove(10_000)))
    // Block-head lag: drop if behind tip by ≥16 blocks or ≥30s. Not
    // probed: lag comes from the state poller and real traffic, never
    // from probe responses, so probing a lagging upstream re-admits it
    // no sooner and only bills its vendor.
    .excludeIf(any(blockNumberLagAbove(16), blockSecondsLagAbove(30)), { probe: false })
    // Outage safety net: if everyone failed the health excludes, fall
    // back to the raw set rather than failing closed.
    .whenEmpty(() => upstreams);

  // Throttling: demote synced-but-throttled upstreams to the tail behind
  // unthrottled healthy primaries rather than hard-excluding them. Keeping
  // them in the ranked order lets normal failover absorb 429 bursts without
  // routing realtime reads to lagging peers or leaking into tier:fallback.
  const [throttled, fresh] = base.partition(all(samplesAbove(10), throttleRateAbove(0.4)));

  let ranked;
  if (fresh.length > 0) {
    // Tier split on unthrottled survivors: prefer non-fallback; fall back to
    // tier:fallback when every non-fallback upstream is throttled or excluded.
    // stickyPrimary stays scoped to the unthrottled set so a throttled
    // upstream cannot hold primary stickiness.
    const tier = fresh
      .preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })
      .sortByScore(PREFER_FASTEST)
      .stickyPrimary({ hysteresis: 0.30, minSwitchInterval: '30s' });
    const demoted = throttled.length > 0
      ? (tier.some(u => !(u.tags || []).includes('tier:fallback'))
          ? throttled.byTag('!tier:fallback')
          : throttled)
      : [];
    ranked = demoted.length > 0
      ? tier.union(demoted.sortByScore(PREFER_FASTEST))
      : tier;
  } else {
    // Every surviving upstream is throttled: apply tier split and rank them
    // directly so primaries still precede tier:fallback and stay sticky.
    ranked = throttled
      .preferTag('!tier:fallback', { minHealthy: 1, fallback: 'tier:fallback' })
      .sortByScore(PREFER_FASTEST)
      .stickyPrimary({ hysteresis: 0.30, minSwitchInterval: '30s' });
  }

  // Shadow-mirror sampled real traffic to upstreams excluded for errors
  // or latency, in the background, so they accumulate fresh tracker
  // samples without touching real user traffic. sampleRate=0.1 bounds
  // the per-excluded-upstream probe RPS on high-RPS networks;
  // minSamples=10 ensures even low-traffic networks probe enough to
  // clear the chain's `samplesAbove(N)` gates on re-admission.
  // maxConcurrent=4 is the absolute concurrent cap per upstream.
  // Per-upstream opt-out via `routing.probe: off`.
  return ranked
    .probeExcluded({ sampleRate: 0.1, minSamples: 10, minSamplesWindow: '60s', maxConcurrent: 4, timeout: '10s' });
}
