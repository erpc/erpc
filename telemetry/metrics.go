package telemetry

import (
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	MetricUnexpectedPanicTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "unexpected_panic_total",
		Help:      "Total number of unexpected panics.",
	}, []string{"scope", "extra", "error"})

	MetricUpstreamRequestTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_total",
		Help:      "Total number of actual requests to upstreams.",
	}, []string{"project", "vendor", "network", "upstream", "category", "attempt", "composite", "finality", "user", "agent_name"})

	MetricUpstreamErrorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_errors_total",
		Help:      "Total number of errors for actual requests towards upstreams.",
	}, []string{"project", "vendor", "network", "upstream", "category", "error", "severity", "composite", "finality", "user", "agent_name"})

	MetricUpstreamSkippedTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_skipped_total",
		Help:      "Total number of requests skipped by upstreams.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "user", "agent_name"})

	MetricUpstreamMissingDataErrorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_missing_data_error_total",
		Help:      "Total number of requests where upstream is missing data or not synced yet.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "user", "agent_name"})

	MetricUpstreamEmptyResponseTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_empty_response_total",
		Help:      "Total number of non-present (empty_set or absent) responses from upstreams.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "user", "agent_name"})

	MetricUpstreamResultPresenceTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_result_presence_total",
		Help:      "Total number of successful upstream JSON-RPC responses by semantic ResultPresence (present, empty_set, absent).",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "presence"})

	MetricUpstreamBlockHeadLag = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_block_head_lag",
		Help:      "Total number of blocks (head) behind the corroborated network head (second-highest upstream head).",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamFinalizationLag = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_finalization_lag",
		Help:      "Total number of finalized blocks behind the corroborated network finalized head (second-highest upstream finalized head).",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamLatestBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_latest_block_number",
		Help:      "Latest block number of upstreams.",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamFinalizedBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_finalized_block_number",
		Help:      "Finalized block number of upstreams.",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamCallGasCap = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_call_gas_cap",
		Help:      "Most gas an upstream lets one eth_call use, as eRPC last measured it.",
	}, []string{"project", "vendor", "network", "upstream"})

	// MetricUpstreamSvmFirstAvailableSlot is an upstream's oldest stored block,
	// from getBlocksWithLimit(0, 1). It is probed, and routing uses it, only
	// for an upstream whose svm.blockAvailability declares a
	// firstAvailableSlotPlus bound.
	// Absent until the first successful observation, because an unobserved
	// floor is treated as "no constraint" rather than as 0.
	MetricUpstreamSvmFirstAvailableSlot = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_svm_first_available_slot",
		Help:      "Oldest block an SVM upstream serves, from getBlocksWithLimit(0, 1) (probed only when firstAvailableSlotPlus is declared).",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricCacheConnectorEarliestBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_earliest_block_number",
		Help:      "Earliest block number available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricCacheConnectorLatestBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_latest_block_number",
		Help:      "Latest block number available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricCacheConnectorFinalizedBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_finalized_block_number",
		Help:      "Finalized block number available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricCacheConnectorEarliestBlockTimestamp = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_earliest_block_timestamp_seconds",
		Help:      "Unix timestamp (seconds) of the earliest block available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricCacheConnectorLatestBlockTimestamp = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_latest_block_timestamp_seconds",
		Help:      "Unix timestamp (seconds) of the latest block available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricCacheConnectorFinalizedBlockTimestamp = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "cache_connector_finalized_block_timestamp_seconds",
		Help:      "Unix timestamp (seconds) of the finalized block available in a read-through cache connector, per network.",
	}, []string{"connector", "network"})

	MetricNetworkLatestBlockTimestampDistance = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_latest_block_timestamp_distance_seconds",
		Help:      "Distance in seconds between the latest block timestamp and current time for a network.",
	}, []string{"project", "network", "origin"})

	MetricNetworkDynamicBlockTime = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_dynamic_block_time_milliseconds",
		Help:      "Dynamically computed block time per network in milliseconds.",
	}, []string{"project", "network"})

	MetricNetworkCallGasCap = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_call_gas_cap",
		Help:      "Most gas one eth_call may use on the network: evm.callGasCap, else the highest cap evm.callGasCapQuorum of its upstreams give; eRPC lowers a larger gas to it.",
	}, []string{"project", "network"})

	MetricUpstreamWebsocketConnected = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_websocket_connected",
		Help:      "Whether the upstream WebSocket connection is currently established (1) or down/wedged (0).",
	}, []string{"project", "vendor", "network", "upstream"})

	// MetricUpstreamWebsocketHeadsStallReconnectsTotal counts reconnects
	// forced because an upstream's newHeads subscription went silent while
	// the same upstream's polled head kept advancing. Any increase means a
	// node dropped a live subscription without closing it.
	MetricUpstreamWebsocketHeadsStallReconnectsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_websocket_heads_stall_reconnects_total",
		Help:      "Upstream WebSocket reconnects forced by a silent newHeads subscription while the upstream head advanced.",
	}, []string{"project", "network", "upstream"})

	MetricWebsocketConnectionsActive = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "websocket_connections_active",
		Help:      "Open client WebSocket connections.",
	}, []string{"project"})

	MetricWebsocketNotificationsSentTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "websocket_notifications_sent_total",
		Help:      "Subscription notifications written to clients.",
	}, []string{"project", "network", "kind"})

	MetricWebsocketNotificationBytesTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "websocket_notification_bytes_total",
		Help:      "JSON bytes of subscription notifications written to clients, without cost frame headers.",
	}, []string{"project", "network", "kind"})

	MetricUpstreamSubscriptionsActive = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_subscriptions_active",
		Help:      "eth_subscribe subscriptions live on upstream WebSocket connections; one per topic a source feeds.",
	}, []string{"project", "network", "upstream", "kind"})

	MetricUpstreamSubscriptionEventsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_subscription_events_total",
		Help:      "Subscription notifications received from upstreams, before dedup.",
	}, []string{"project", "network", "upstream", "kind"})

	MetricUpstreamSubscriptionEventBytesTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_subscription_event_bytes_total",
		Help:      "Bytes of subscription notifications received from upstreams, before dedup.",
	}, []string{"project", "network", "upstream", "kind"})

	MetricUpstreamSubscriptionHeadsSupersededTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_subscription_heads_superseded_total",
		Help:      "newHeads pushes dropped before intake: with 64 heads queued for intake, a newer push supersedes the oldest queued one.",
	}, []string{"project", "network", "upstream"})

	MetricSubscriptionDedupDroppedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "subscription_dedup_dropped_total",
		Help:      "Upstream subscription events dropped as duplicates of an event already delivered.",
	}, []string{"project", "network", "kind"})

	MetricSubscriptionDedupEntries = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "subscription_dedup_entries",
		Help:      "Transaction hashes held by the network's mempool feed dedup set: those added within 60s, at most 100,000 per network.",
	}, []string{"project", "network"})

	MetricNetworkSubscriptionLastHeadTimestamp = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_subscription_last_head_timestamp_seconds",
		Help:      "Unix time the network-wide chain tracker's head last changed.",
	}, []string{"project", "network"})

	// MetricChainTrackerSourceHeadsTotal counts every source header intake
	// handled, by outcome: voted, duplicate, malformed, gated_identity,
	// gated_integrity, gated_voter.
	MetricChainTrackerSourceHeadsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_source_heads_total",
		Help:      "Source headers handled by network intake, by outcome.",
	}, []string{"project", "network", "upstream", "outcome"})

	// MetricUpstreamReportAgeSeconds is how long the lag reference has stood
	// above an upstream's newest report, by evidence: number (its shared
	// counter) or hash (its newest hash vote; +Inf without one).
	MetricUpstreamReportAgeSeconds = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_report_age_seconds",
		Help:      "How long the lag reference has stood above the upstream's newest report, by evidence: number or hash.",
	}, []string{"project", "network", "upstream", "evidence"})

	MetricSourceResubscribeTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "source_resubscribe_total",
		Help:      "Pending-transaction topics a push source subscribed again after 60s without a message while heads carried transactions.",
	}, []string{"project", "network", "upstream", "topic"})

	MetricSharedCounterRemoteRejectedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "shared_counter_remote_rejected_total",
		Help:      "Remote shared counter states this instance rejected, by reason (non_positive, small_rollback, held_rollback, stale_timestamp, malformed).",
	}, []string{"reason"})

	MetricChainTrackerReanchorTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_reanchor_total",
		Help:      "Times a chain tracker's pins moved to another tree of held headers.",
	}, []string{"project", "network"})

	// MetricChainTrackerHeaderProofTotal counts the headers the network-wide
	// chain tracker held, by what their hash proves under the registered
	// header formats: verified; mismatch (after a header of the network
	// verified, the network's format encodes it to another hash: q holders);
	// unverified (any other: served at one holder); reason unencodable or
	// hash_differs for the last two.
	MetricChainTrackerHeaderProofTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_header_proof_total",
		Help:      "Headers the network-wide chain tracker held, by hash proof (verified, unverified, mismatch) and reason (unencodable, hash_differs).",
	}, []string{"project", "network", "proof", "reason"})

	MetricChainTrackerResetTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_reset_total",
		Help:      "Times a chain tracker reset to empty after 3 panics in a row.",
	}, []string{"project", "network"})

	MetricChainTrackerLatestReadTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_latest_read_total",
		Help:      "Client eth_getBlockByNumber(latest) attempts sent upstream as the tag, each that upstream's poll of latest, by outcome: served (the view included the answer), head (the view's Head block served instead), failed (no answer).",
	}, []string{"project", "network", "outcome"})

	MetricChainTrackerSettleTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_settle_total",
		Help:      "Chain tracker settle rounds, by why they started (tie, dispute, fork, recheck) and outcome (decided, undecided).",
	}, []string{"project", "network", "reason", "outcome"})

	MetricChainTrackerFetchTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_fetch_total",
		Help:      "Chain tracker fetches by kind (header, receipts, logs, logs_hash: the logs gate's one header lookup by blockHash, bloom_trust: a block's receipts fetched to earn or keep the trust the logs gate's bloom verdicts need), scheduler class and outcome (ok, error, capacity: every upstream tried refused for capacity).",
	}, []string{"project", "network", "kind", "class", "outcome"})

	MetricChainTrackerFetchSlots = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_fetch_slots",
		Help:      "Current share of the chain fetch scheduler's slots per class.",
	}, []string{"project", "network", "class"})

	MetricTaps = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "taps",
		Help:      "Open taps: consumers reading a chain feed from their own cursor.",
	}, []string{"project", "network", "transport", "kind"})

	MetricTapEndTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "tap_end_total",
		Help:      "Taps ended, by reason (out_of_range, lagging) and detail (below_window, fork_left_window, cursor_unknown, receipts_timeout, reorg_depth; lag).",
	}, []string{"project", "network", "transport", "kind", "reason", "detail"})

	MetricChainTrackerInvariantViolationsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_invariant_violations_total",
		Help:      "Chain-tracking invariant violations, by invariant; every one but final_hash_changed (a followed majority revert of a finalized block) must stay 0.",
	}, []string{"project", "network", "invariant"})

	MetricTapPromiseBrokenTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "tap_promise_broken_total",
		Help:      "Block reads (eth_getBlockByNumber, eth_getBlockByHash, eth_getBlockReceipts, eth_getLogs by blockHash) whose final answer was null or a missing-data error, for a block within reorgWindow at or below the highest block a tap of any instance sharing state wrote before the read began; must stay 0.",
	}, []string{"project", "network", "method"})

	MetricChainTrackerConfirmLagBlocks = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_confirm_lag_blocks",
		Help:      "Blocks between the network-wide chain tracker's highest pin and its view's Head.",
	}, []string{"project", "network"})

	MetricNetworkPollDemand = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_poll_demand",
		Help:      "1 while the network has poll demand on this instance (a client request within pollDemandCooldown, or an open tap), 0 in a quiet spell, when its upstreams' state polls stop.",
	}, []string{"project", "network"})

	// MetricHeadClockTotal counts a lane's block clock fetches, one per
	// answer, by the upstream asked, kind (rung, probe, retry, vote,
	// catch_up, guarantee, holder, edge, cold, held: a by-hash answer's
	// block fetched by number, ahead: the shared early fetch, its block by
	// number) and outcome: new (a new block), early (a rung's, probe's or
	// retry's answer: the block was not there yet; an ahead fetch answered
	// null), behind (another channel brought the block first), same
	// (another kind's answer brought none), failed, joined (another fetch
	// met the Ask: no fetch), dropped (answered after a clock reset), and
	// skipped_push (a probe a push or another local fetch made needless:
	// no fetch, so no upstream). Fetches are every outcome but joined and
	// skipped_push.
	MetricHeadClockTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "head_clock_total",
		Help:      "Block clock fetches of a lane's chain tracker, by upstream asked (empty for skipped_push), kind (rung, probe, retry, vote, catch_up, guarantee, holder, edge, cold, held, ahead) and outcome (new, early, behind, same, failed, joined, dropped, skipped_push).",
	}, []string{"project", "network", "lane", "upstream", "kind", "outcome"})

	MetricHeadViewLagSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "head_view_lag_seconds",
		Help:      "Time from a block's first local sight to the swap of the lane view that made it Head.",
		Buckets:   []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"project", "network", "lane"})

	MetricHeadSightDelaySeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "head_sight_delay_seconds",
		Help:      "Time from a block's timestamp to its first sight on this instance, by the channel that brought it (poll, push, fork_poll, cache, read, held). Whole-second timestamps read up to 1 s high on chains faster than 1 s.",
		Buckets:   []float64{0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 6, 10},
	}, []string{"project", "network", "via"})

	MetricHeadArrivalDelaySeconds = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "head_arrival_delay_seconds",
		Help:      "Average time (each new block weighs 1/8) from a block's timestamp to its arrival on this instance from one source upstream, by bound: hit (its first answer holding the block, an upper bound for a fetch), miss (send of its last answer below the block when that was a fetch, a lower bound).",
	}, []string{"project", "network", "upstream", "bound"})

	MetricHeadClockOffsetBlocks = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "head_clock_offset_blocks",
		Help:      "A lane block clock's offset: where its ladder's last rung aims, in block times after the predicted sight, in [-0.5, 1].",
	}, []string{"project", "network", "lane"})

	MetricHeadFirmLagBlocks = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "head_firm_lag_blocks",
		Help:      "Blocks between a lane view's Head and its Firm: the thin region.",
	}, []string{"project", "network", "lane"})

	MetricHeadHoldWaitSeconds = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "head_hold_wait_seconds",
		Help:      "A lane clock's learned hold time per upstream, by bound: after (longest current hold bound, while one held), wait (a held block's attempt wait), sure (after, once clockFit bounds fill the window).",
	}, []string{"project", "network", "lane", "upstream", "bound"})

	// MetricNetworkServedTipBlockNumber is the block number the network actually
	// advertises/serves as the tip for a block tag (axis=latest|finalized): the
	// freshest block at least servedTip.quorum eligible upstreams already have
	// (see common.PickServedTip). lane="all" is the network-wide pick; a named
	// lane is a use-upstream group's own pick (present only for networks
	// receiving targeted traffic).
	MetricNetworkServedTipBlockNumber = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_served_tip_block_number",
		Help:      "Block number served/advertised as the tip (freshest block at least servedTip.quorum eligible upstreams already have). lane=\"all\" = network-wide; a named lane = a use-upstream group's own tip.",
	}, []string{"project", "network", "lane", "axis"})

	// MetricNetworkServedTipLagBlocks is the deliberate, bounded served-tip lag:
	// blocks the served tip sits behind the corroborated freshest upstream view
	// at pick time (Freshest - Tip). Computed at the same instant as the pick,
	// so it is exact (no cross-metric scrape skew).
	MetricNetworkServedTipLagBlocks = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_served_tip_lag_blocks",
		Help:      "Blocks the served tip sits behind the corroborated freshest upstream view at pick time, per network, lane and axis. lane=\"all\" is the network-wide pick; a named lane is a use-upstream group's own pick.",
	}, []string{"project", "network", "lane", "axis"})

	// MetricNetworkServedTipAdvanceAgeSeconds is the time since this process
	// first observed the served-tip VALUE or last observed it change, exported
	// at pick time. This is the universal stuck-tip detector: regardless of
	// WHICH mechanism would freeze the tip (a failure mode nobody predicted
	// included), a healthy network advances every block or two, so
	// `age >> block time` on the network-wide lane, which is evaluated every
	// second whatever the traffic, is always alert-worthy. A process started
	// on a halted chain reads its age from its first value; absent until the
	// process observes a first value.
	MetricNetworkServedTipAdvanceAgeSeconds = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "network_served_tip_advance_age_seconds",
		Help:      "Seconds since this process first saw the served-tip value or last saw it change (exported at pick time); absent before a first value; sustained high values on a live chain = stuck tip.",
	}, []string{"project", "network", "lane", "axis"})

	// MetricNetworkServedTipRegressionTotal counts the TRANSITIONS into a guard
	// state: a pick fell further than the configured tolerance below the
	// corroborated live head, i.e. a ballot poisoned by values that are not head
	// observations (e.g. two capped legacy upstreams voting their
	// blockAvailability.upper bound). outcome="held" = the network started
	// serving its last corroborated pick instead; outcome="failed_open" = a hold
	// outlasted the guard's window and the pick is served as computed.
	//
	// TRANSITIONS, NOT EVALUATIONS: the served tip is computed several times per
	// request, so a per-evaluation counter would scale with RPS and report one
	// sustained regression as thousands. One sustained hold is +1 held, then +1
	// failed_open if it never recovers — which is what makes any non-zero rate
	// alert-worthy.
	MetricNetworkServedTipRegressionTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_served_tip_regression_total",
		Help:      "Transitions into a served-tip regression-guard state (counts state ENTRIES, not evaluations; any nonzero rate is alert-worthy), by outcome: held = the last corroborated pick is being served instead of a pick far below the corroborated live head; failed_open = that hold outlasted the guard's window and the pick is served as computed.",
	}, []string{"project", "network", "lane", "axis", "outcome"})

	// MetricUpstreamHeadBenchedTotal counts the times the health tracker benched
	// an upstream's head: it stayed behind peers that kept advancing (stalled,
	// or replaying far behind the tip) for its stall window. A benched upstream
	// votes in no served-tip ballot and is not the network lag reference until
	// its head catches up with the live ones.
	MetricUpstreamHeadBenchedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_head_benched_total",
		Help:      "Times an upstream's head was benched out of the served-tip ballots and the network lag reference: it stayed behind peers that kept advancing for its stall window.",
	}, []string{"project", "vendor", "network", "upstream"})

	// MetricWebsocketRejectedTotal counts client WebSocket connections and
	// subscriptions refused by the instance-wide caps or during shutdown, by
	// reason: conn_global, conn_per_ip, sub_global or shutting_down.
	MetricWebsocketRejectedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "websocket_rejected_total",
		Help:      "Client WebSocket connections and subscriptions refused by server.webSocket caps or during shutdown, by reason (conn_global, conn_per_ip, sub_global, shutting_down).",
	}, []string{"project", "reason"})

	MetricUpstreamCordoned = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_cordoned",
		Help:      "Whether upstream is un/cordoned (excluded from routing by selection policy).",
	}, []string{"project", "vendor", "network", "upstream", "category", "reason"})

	// ── Selection-policy engine metrics (see internal/policy + spec §8.2).
	// Cardinality is fixed (no per-method category like the legacy
	// scoreMetricsMode knob); operators don't get to dial it down per project.

	MetricSelectionPosition = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "selection_position",
		Help:      "Selection-policy output position for an upstream: 0 = primary, 1+ = runner-up, -1 = excluded this tick.",
	}, []string{"project", "network", "method", "upstream"})

	MetricSelectionHeldPosition = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "selection_held_position",
		Help:      "Held-ranking position for an upstream (finalized block reads on a network with a frozen upstream): 0 = primary, 1+ = runner-up, -1 = excluded; absent while the slot runs no held ranking. finality is the slot's (\"*\" unless evalScope splits by finality).",
	}, []string{"project", "network", "method", "finality", "upstream"})

	MetricSelectionRejectionTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_rejection_total",
		Help:      "Number of ticks each upstream was rejected by a specific std-lib step.",
	}, []string{"project", "network", "method", "upstream", "step"})

	MetricSelectionPrimarySwitchTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_primary_switch_total",
		Help:      "Primary-upstream changes per (project, network, method, from, to).",
	}, []string{"project", "network", "method", "from", "to"})

	MetricSelectionEvalDurationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "selection_eval_duration_seconds",
		Help:      "Per-tick eval latency for the selection policy.",
		Buckets:   []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
	}, []string{"project", "network", "method"})

	MetricSelectionEvalErrorsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_eval_errors_total",
		Help:      "Eval failures by kind (timeout, throw, invalid_return, fallback_default).",
	}, []string{"project", "network", "method", "kind"})

	MetricSelectionEligibleUpstreams = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "selection_eligible_upstreams",
		Help:      "Count of upstreams returned by the most recent tick.",
	}, []string{"project", "network", "method"})

	// ── Selection-policy detail metrics. Bounded cardinality:
	//   * `score`, `excluded_seconds`, `readmit_total`, `sticky_hold_total`:
	//     per (project, network, method, upstream).
	//   * `exclusion_total`: same plus a `reason` slug bounded by the set of
	//     predicate factories. Compound predicates (`any`/`all`/`not`) emit
	//     one increment per LEAF reason that tripped, attributing exclusion
	//     to the actual signal rather than the compound boilerplate.
	//   * `readmit_age_seconds`: per (project, network, method) only — the
	//     per-upstream "how long out before readmit" lives in spans/logs.

	MetricSelectionScore = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "selection_score",
		Help:      "Per-upstream score produced by `sortByScore`. Lower = better. Missing for upstreams that bypassed scoring (probeExcluded/forceInclude additions and policies without a sortByScore step).",
	}, []string{"project", "network", "method", "upstream"})

	MetricSelectionExclusionTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_exclusion_total",
		Help:      "Per-upstream exclusion events labelled by the leaf-predicate slug that tripped (`error_rate_above`, `latency_p95_above`, `block_head_lag_above`, ...). Compound predicates emit one increment per leaf — exclusion is attributed to the actual signal, not the combinator.",
	}, []string{"project", "network", "method", "upstream", "reason"})

	MetricSelectionShadowExclusionTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_shadow_exclusion_total",
		Help:      "Per-upstream WOULD-HAVE-BEEN-EXCLUDED events from `shadowExcludeIf` predicates. Same leaf-slug attribution as `selection_exclusion_total`, but the upstream stays in rotation — meant for safely auditioning a new (or removed) exclusion rule in production before promoting it to a real `excludeIf`.",
	}, []string{"project", "network", "method", "upstream", "reason"})

	MetricSelectionMethodBlockTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_method_block_total",
		Help:      "Ticks where `blockMethods` blocked an upstream for one method; it stays in rotation for other methods. `method` is the blocked method, `reason` the leaf-predicate slug.",
	}, []string{"project", "network", "method", "upstream", "reason"})

	MetricSelectionExcludedSeconds = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "selection_excluded_seconds",
		Help:      "Wall-clock seconds the upstream has been continuously excluded. `0` when in rotation. Alert on `> 600` for `stuck excluded > 10m`.",
	}, []string{"project", "network", "method", "upstream"})

	MetricSelectionReadmitTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_readmit_total",
		Help:      "Times an upstream was readmitted into rotation after a period of exclusion (transition from excluded → in-list).",
	}, []string{"project", "network", "method", "upstream"})

	MetricSelectionReadmitAgeSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "selection_readmit_age_seconds",
		Help:      "Distribution of `now - excludedSince` at readmit time. Tall left tail = readmitting too eagerly (probable flap); tall right tail = readmit cooldown too generous.",
		Buckets:   []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
	}, []string{"project", "network", "method"})

	MetricSelectionStickyHoldTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_sticky_hold_total",
		Help:      "Ticks where `stickyPrimary` actively held the primary that would otherwise have flipped (challenger had a lower score AND/OR cooldown still in effect). The ratio against `selection_primary_switch_total` reveals how much smoothing the chain is doing.",
	}, []string{"project", "network", "method", "upstream"})

	// Probe family — shadow-mirror traffic the selection policy fires
	// at currently-excluded upstreams via `probeExcluded(...)`. Cardinality:
	// `network × upstream × method` for requests/errors; `network × reason`
	// for skip/drop counters (reason is a small fixed enum).

	MetricSelectionProbeRequests = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_probe_requests_total",
		Help:      "Probe-mirror requests sent to a currently-excluded upstream. Drives the re-admission story: as `errorRateAbove` predicates see the upstream's fresh shadow samples improve, it falls out of the excluded set on the next tick. Pairs with `selection_probe_errors_total` for probe-side error rate.",
	}, []string{"network", "upstream", "method"})

	MetricSelectionProbeErrors = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_probe_errors_total",
		Help:      "Probe-mirror requests that returned an error. Same upstream/method as requests; reason ∈ {timeout, throttled, auth, skipped, error}.",
	}, []string{"network", "upstream", "method", "reason"})

	MetricSelectionProbeSkipped = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_probe_skipped_total",
		Help:      "Probe candidates that were skipped before firing. reason ∈ {write_method, opt_out, sampled_out, max_concurrent, no_method}. `write_method` and `opt_out` are safety/policy gates; `sampled_out` and `max_concurrent` are throughput controls.",
	}, []string{"network", "reason"})

	MetricSelectionProbeDropped = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "selection_probe_dropped_total",
		Help:      "Probe-bus publishes that were dropped before reaching the dispatcher (the per-network feed channel was full). The request path NEVER blocks on the bus — overflow becomes a lost sample, not a stalled forward.",
	}, []string{"network", "reason"})

	MetricUpstreamCordonEventTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_cordon_event_total",
		Help:      "Admin-driven cordon transitions. `action` ∈ {`cordon`,`uncordon`}.",
	}, []string{"project", "network", "upstream", "action"})

	MetricAdminCachePurgeTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "admin_cache_purge_total",
		Help:      "Admin erpc_purgeCache outcomes per connector. result ∈ {ok, dry_run, unsupported, error}.",
	}, []string{"project", "network", "connector", "result"})

	MetricUpstreamCordonDurationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "upstream_cordon_duration_seconds",
		Help:      "Time an upstream stayed cordoned, observed on each uncordon. Long tails are typically real outages; very short cordons are usually manual mis-fires.",
		Buckets:   []float64{1, 10, 60, 300, 900, 1800, 3600, 7200, 21600, 86400},
	}, []string{"project", "network", "upstream"})

	MetricUpstreamStaleLatestBlock = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_stale_latest_block_total",
		Help:      "Total number of times an upstream returned a stale (vs others) latest block number.",
	}, []string{"project", "vendor", "network", "upstream", "category"})

	MetricUpstreamStaleUpperBound = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_stale_upper_bound_total",
		Help:      "Total number of times a request was skipped due to upstream latest block being less than requested upper bound block.",
	}, []string{"project", "vendor", "network", "upstream", "category", "confidence"})

	MetricUpstreamStaleLowerBound = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_stale_lower_bound_total",
		Help:      "Total number of times a request was skipped due to requested lower bound block being less than upstream's available block range.",
	}, []string{"project", "vendor", "network", "upstream", "category", "confidence"})

	// MetricIntegrityViolation counts data-integrity check violations by the
	// individual check id and the verdict applied. "reject" means the response
	// was converted to a content-validation error and failed over to another
	// upstream; "soft_flag" means a reorg-sensitive mismatch on unfinalized data
	// was recorded but the response was still served. Only fires on a violation
	// (passes/skips are not counted) so cardinality stays low. The denominator
	// for a violation rate is the existing per-method request counter.
	MetricIntegrityViolation = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_violation_total",
		Help:      "Total data-integrity check violations, by check id, verdict (reject = failed over; soft_flag = recorded but served) and target-block finality (finalized/unfinalized/unknown — separates genuine finalized/deterministic catches from reorg-prone unfinalized ones).",
	}, []string{"project", "vendor", "network", "upstream", "category", "check", "verdict", "finality"})

	// MetricIntegrityCheckSuspendedTotal counts integrity checks suspended
	// for a network (spec §6.9): header checks no header passed at 2 heights
	// in a row, the bloom check 8 blocks in a row mismatched.
	MetricIntegrityCheckSuspendedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_check_suspended_total",
		Help:      "Integrity checks suspended for a network because no answer passed them at heights in a row, from vendors that meet the evidence quorum.",
	}, []string{"project", "network", "check"})

	// MetricUpstreamStateProvenBlock is the highest block at which the state
	// probe PROVED the upstream holds that block's state (execution-context
	// call and/or getProof verified against the follower's verified header).
	MetricUpstreamStateProvenBlock = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_state_proven_block",
		Help:      "Highest block at which the integrity state probe proved this upstream holds the state trie.",
	}, []string{"project", "vendor", "network", "upstream"})

	// MetricUpstreamStateProvenLag is claimed latest minus proven — how far the
	// upstream's claims outrun what it has actually proven. The headline
	// number for the silent-stale-state problem.
	MetricUpstreamStateProvenLag = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_state_proven_lag",
		Help:      "Blocks between the upstream's claimed latest and its state-proven head.",
	}, []string{"project", "vendor", "network", "upstream"})

	// MetricUpstreamStateProbe counts probe outcomes, by probe kind
	// (context = execution-context call at a pinned block, proof = eth_getProof,
	// latest = execution-context call at the "latest" tag) and outcome
	// (match/stale/pin_ignored/mismatch/unsupported/error).
	MetricUpstreamStateProbe = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_state_probe_total",
		Help:      "Total state-trie probes by kind (context/proof/latest) and outcome (match/stale/pin_ignored/mismatch/unsupported/error).",
	}, []string{"project", "vendor", "network", "upstream", "probe", "outcome"})

	// MetricUpstreamTagStateStale is 1 while the tag-state gate skips the
	// upstream for tag requests: its "latest" state is stale (spec §6.11).
	MetricUpstreamTagStateStale = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_tag_state_stale",
		Help:      "1 while the upstream's \"latest\" state is stale and the tag-state gate skips it for tag requests.",
	}, []string{"project", "network", "upstream"})

	// MetricUpstreamTagStateAllStaleTotal counts tag requests whose every
	// routed upstream was stale: routed to the highest tag-state head, or
	// refused when that head is more than 60s behind Latest.
	MetricUpstreamTagStateAllStaleTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_tag_state_all_stale_total",
		Help:      "Tag requests whose every routed upstream had stale \"latest\" state, by outcome (routed/refused).",
	}, []string{"project", "network", "outcome"})

	// MetricChainTrackerHead is the head of a chain tracker: the highest pin.
	MetricChainTrackerHead = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_head",
		Help:      "Head (highest pinned block) of a chain tracker.",
	}, []string{"project", "network", "group"})

	// MetricChainTrackerLag is how far a tracker's head trails the network's
	// served tip.
	MetricChainTrackerLag = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_lag",
		Help:      "Blocks between the network's served tip and a chain tracker's head.",
	}, []string{"project", "network", "group"})

	// MetricChainTrackerReorgDepth observes how many pinned blocks each reorg
	// of a chain tracker reverted. A depth of 1-2 is routine chain churn; a
	// deep tail means evm.chainTracker.reorgWindow needs to cover it.
	MetricChainTrackerReorgDepth = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "chain_tracker_reorg_depth",
		Help:      "Depth (pinned blocks reverted) of each reorg a chain tracker followed.",
		Buckets:   []float64{1, 2, 3, 5, 8, 13, 21, 34, 64, 128, 256},
	}, []string{"project", "network", "group"})

	// MetricTapDeliverySeconds observes, per block a tap writes, the time
	// from when the block became deliverable (it reached the confirmed
	// head, or the logs head for a logs tap) to its write.
	MetricTapDeliverySeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "tap_delivery_seconds",
		Help:      "Seconds from a block's ready stamp (confirmed head; logs head for a logs tap) to the end of a tap's write of it.",
		Buckets:   []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	}, []string{"transport", "kind"})

	// MetricIntegrityCheck counts EVERY integrity check evaluation by outcome:
	// pass (ran, no violation), skip (could not evaluate — unmodeled field /
	// hashes-only response / missing data), reject (failed → response failed
	// over), soft_flag (reorg-sensitive mismatch recorded but served), off
	// (disabled for this finality or check). Sum over outcomes = total attempts.
	// Higher volume than the violation counter (one series per check per request).
	MetricIntegrityCheck = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_check_total",
		Help:      "Total integrity check evaluations by outcome (pass/skip/reject/soft_flag/reconfirmed/off — reconfirmed = a pin-anchored mismatch that cleared once the stale pin was re-confirmed against a fresh canonical fetch, i.e. a reorg, not corruption); the sum across outcomes is total attempts.",
	}, []string{"project", "vendor", "network", "upstream", "category", "check", "outcome"})

	// MetricIntegrityAuxRequest counts auxiliary requests issued by integrity
	// checks — upstream requests that are NOT part of the user's request
	// (canonical header/receipts corroboration, the logs gate's), by kind and
	// outcome.
	MetricIntegrityAuxRequest = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_aux_request_total",
		Help:      "Total auxiliary requests issued by integrity checks, beyond the user's request, by node group, kind (canonical_header/canonical_receipts; the logs gate's logs_probe: an eth_getLogs ask of another holder or the re-ask, logs_hash: its header lookup of a blockHash, bloom_trust: a block's receipts fetched to earn or keep bloom trust), the actual method sent, target-block finality (finalized/unfinalized/unknown) and outcome (ok/error).",
	}, []string{"project", "vendor", "network", "upstream", "group", "kind", "method", "finality", "outcome"})

	// MetricIntegritySaved counts requests the integrity module SAVED: a check
	// rejected a bad response, the request failed over, and a good response was
	// ultimately served — i.e. without the module the client would have received
	// a wrong/invalid response. Incremented once per saved request.
	MetricIntegritySaved = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_saved_total",
		Help:      "Total requests where integrity rejected a bad response and a retry returned a good one (a wrong/invalid response prevented), by target-block finality (finalized/unfinalized/unknown).",
	}, []string{"project", "network", "category", "finality"})

	// MetricIntegrityFailed counts requests that FAILED toward the user because of
	// the integrity module: a check rejected a response and no good response was
	// found (every candidate failed), so the request errored instead of serving
	// bad data. The `check` label is the last rejecting check — the "why".
	MetricIntegrityFailed = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_failed_total",
		Help:      "Total requests that failed toward the user due to integrity (a check rejected and no good response was found), by the rejecting check and target-block finality (finalized/unfinalized/unknown).",
	}, []string{"project", "network", "category", "check", "finality"})

	// MetricIntegrityFallbackServed counts requests where a fallback-eligible
	// rejection (recordOnly verdict escalated by autoCorrectWhenPossible)
	// hunted a validated replacement, found none, and served the flagged
	// original instead of an error. The count is the residual "suspect data
	// served" volume — zero is the goal; a persistent rate on one check is
	// the same protocol-invalid signature MetricIntegrityProtocolSuspect
	// tracks for hard failures.
	MetricIntegrityFallbackServed = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_fallback_served_total",
		Help:      "Total requests where no validated replacement was found and the flagged original was served (recordOnly policy with autoCorrectWhenPossible), by the rejecting check and target-block finality.",
	}, []string{"project", "network", "category", "check", "finality"})

	// MetricIntegrityProtocolSuspect counts times a (network, check) pair showed
	// the ALL-UPSTREAM signature: repeated request failures where that check
	// rejected and no upstream produced an acceptable response. A check that
	// rejects across every vendor of a chain is protocol-invalid for that chain
	// far more often than it is catching corruption (independent vendors do not
	// corrupt identically), and because it defeats failover it converts directly
	// into client-facing errors. Non-zero here means: review the chain profile.
	MetricIntegrityProtocolSuspect = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "integrity_protocol_suspect_total",
		Help:      "Times a (network, check) hit the all-upstream failure signature (repeated exhaustion within the detector window) — a strong indicator the check is protocol-invalid for that chain rather than catching corruption.",
	}, []string{"project", "network", "check"})

	MetricNetworkEvmGetLogsSplitSuccess = DefineLabeledCounter(prometheus.CounterOpts{

		Namespace: "erpc",
		Name:      "network_evm_get_logs_split_success_total",
		Help:      "Total number of successful split eth_getLogs sub-requests (network-scoped).",
	}, []string{"project", "network", "user", "agent_name"})

	MetricNetworkEvmGetLogsSplitFailure = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_get_logs_split_failure_total",
		Help:      "Total number of failed split eth_getLogs sub-requests (network-scoped).",
	}, []string{"project", "network", "user", "agent_name"})

	// Time a split sub-request waited for a slot of its network's split cap
	// (getLogsSplitNetworkConcurrency). outcome "cancelled" counts waits that
	// ended with the request's context, such as its timeout, before a slot.
	MetricNetworkSplitSlotWaitSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_split_slot_wait_seconds",
		Help:      "Seconds a split sub-request waited for a network split slot.",
		Buckets:   []float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	}, []string{"project", "network", "method", "outcome"})

	MetricNetworkEvmGetLogsForcedSplits = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_get_logs_forced_splits_total",
		Help:      "Total number of eth_getLogs request splits by dimension (block_range, addresses, topics), network-scoped.",
	}, []string{"project", "network", "dimension", "user", "agent_name"})

	MetricNetworkEvmTraceFilterSplitSuccess = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_trace_filter_split_success_total",
		Help:      "Total number of successful split trace_filter/arbtrace_filter sub-requests (network-scoped).",
	}, []string{"project", "network", "method", "user", "agent_name"})

	MetricNetworkEvmTraceFilterSplitFailure = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_trace_filter_split_failure_total",
		Help:      "Total number of failed split trace_filter/arbtrace_filter sub-requests (network-scoped).",
	}, []string{"project", "network", "method", "user", "agent_name"})

	MetricNetworkEvmTraceFilterForcedSplits = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_trace_filter_forced_splits_total",
		Help:      "Total number of trace_filter/arbtrace_filter request splits by dimension (block_range, from_address, to_address), network-scoped.",
	}, []string{"project", "network", "method", "dimension", "user", "agent_name"})

	MetricNetworkEvmVirtualFilterRequestsTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_virtual_filter_requests_total",
		Help:      "Total number of eRPC-managed EVM virtual filter requests by method and outcome.",
	}, []string{"project", "network", "method", "outcome"})

	MetricUpstreamLatestBlockPolled = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_latest_block_polled_total",
		Help:      "Total number of times the latest block was pro-actively polled from an upstream.",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamFinalizedBlockPolled = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_finalized_block_polled_total",
		Help:      "Total number of times the finalized block was pro-actively polled from an upstream.",
	}, []string{"project", "vendor", "network", "upstream"})

	// The "finality" label carries the block-head axis that rolled back --
	// "latest" or "finalized" -- and NOT a common.DataFinalityState like the
	// same-named label on the request metrics. Without it both state pollers
	// write one series, so a consumer cannot tell a customer-visible latest-head
	// rollback apart from a finalized-head one, and cannot alert on the former
	// alone.
	//
	// This is a gauge Set to the SIZE of the last rollback (currentValue -
	// newValue, in blocks). It is not a count and it is never reset, so it is
	// sticky for the life of the process: rate()/increase() are meaningless on
	// it, and a bare "> 0" latches forever after the first rollback.
	MetricUpstreamBlockHeadLargeRollback = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_block_head_large_rollback",
		Help:      "Size in blocks of the most recent large rollback of an upstream's shared block-head counter, per head axis (latest/finalized).",
	}, []string{"project", "vendor", "network", "upstream", "finality"})

	MetricUpstreamWrongEmptyResponseTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_wrong_empty_response_total",
		Help:      "Total number of times an upstream returned a wrong empty response even though other upstreams returned data.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "user", "agent_name"})

	// MetricUpstreamMisbehaviorTotal exports the health tracker's misbehavior
	// ledger — the same events RecordUpstreamMisbehavior feeds into scoring:
	// consensus disputes, integrity deterministic rejects, wrong-empty
	// responses, head rollbacks, and state-probe disproof.
	//
	// Until now that ledger existed only as an in-process RollingCounter, so
	// the only way to see what routing made of an upstream was to read
	// erpc_selection_score and infer. That is not enough to alert on, and not
	// enough to answer "is this upstream misbehaving, and by how much".
	//
	// Labels are a strict subset of erpc_upstream_request_total's, so a rate is
	// a plain division with no relabeling:
	//
	//	sum by (upstream) (rate(erpc_upstream_misbehavior_total[5m]))
	//	  / sum by (upstream) (rate(erpc_upstream_request_total[5m]))
	//
	// Do NOT add a `finality` matcher to both sides of that division. This
	// counter is emitted AFTER the response, where NormalizedRequest.Finality
	// has resolved; erpc_upstream_request_total is emitted BEFORE dispatch,
	// where the same call often cannot resolve yet and reports "unknown"
	// (Finality caches only definitive answers). For methods whose finality
	// depends on the response at all — eth_getBlockByHash and the other
	// hash-addressed lookups — the two counters therefore label the SAME
	// request differently, and a per-finality ratio can exceed 100%. Divide on
	// the unfiltered totals, and use the finality label for attribution only.
	MetricUpstreamMisbehaviorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_misbehavior_total",
		Help:      "Total misbehaviors recorded against an upstream by the health tracker (consensus disputes, integrity rejects, wrong-empty responses, head rollbacks, state-probe disproof). Labels align with erpc_upstream_request_total so a misbehavior rate is a direct division.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality"})

	// MetricGrpcBdsHardTimeoutTotal counts how many BDS gRPC calls hit the
	// hard per-call ceiling (the bounded-wait timeout in SendRequest). A
	// non-zero rate is the smoking-gun indicator of wedged H2 streams.
	MetricGrpcBdsHardTimeoutTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "grpc_bds_hard_timeout_total",
		Help:      "Total number of BDS gRPC calls that hit the bounded-wait hard timeout (caller abandoned the call before grpc-go returned).",
	}, []string{"project", "upstream", "method"})

	// MetricGrpcBdsConnReplacementsTotal counts how many times a BDS pool
	// connection was force-closed by the stuck-call watchdog.
	MetricGrpcBdsConnReplacementsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "grpc_bds_conn_replacements_total",
		Help:      "Total number of BDS pool connections force-closed by the stuck-call watchdog.",
	}, []string{"project", "upstream"})

	MetricNetworkRequestsReceived = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_request_received_total",
		Help:      "Total number of requests received for a network.",
	}, []string{"project", "network", "category", "finality", "user", "agent_name"})

	MetricNetworkMultiplexedRequests = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_multiplexed_request_total",
		Help:      "Total number of multiplexed requests for a network.",
	}, []string{"project", "network", "category", "finality", "user", "agent_name"})

	MetricNetworkStaticResponseServedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_static_response_served_total",
		Help:      "Total number of requests served from a configured static response without contacting any upstream.",
	}, []string{"project", "network", "category"})

	MetricNetworkHedgedRequestTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_hedged_request_total",
		Help:      "Total number of hedged requests towards a network.",
	}, []string{"project", "network", "upstream", "category", "attempt", "finality", "user", "agent_name"})

	MetricNetworkHedgeDiscardsTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_hedge_discards_total",
		Help:      "Total number of hedged requests discarded towards a network (i.e. attempt > 1 means wasted requests).",
	}, []string{"project", "network", "upstream", "category", "attempt", "hedge", "finality", "user", "agent_name"})

	MetricNetworkTimeoutFiredTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_timeout_fired_total",
		Help:      "Total number of requests that were killed by the timeout policy (fixed or quantile-based).",
	}, []string{"project", "network", "category", "finality", "scope"})

	// MetricNetworkNoUpstreamsAvailableTotal counts requests rejected because a
	// network stayed in initialization past NoUpstreamsAvailableAfter with zero
	// upstreams registered. Non-zero means a chain nothing serves is still being
	// asked for — a config or provider-coverage problem, not a traffic one — so
	// alert on it directly rather than inferring it from error-rate ratios.
	MetricNetworkNoUpstreamsAvailableTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_no_upstreams_available_total",
		Help:      "Total number of requests rejected because no upstream could be initialized for the network.",
	}, []string{"project", "network"})

	// MetricUpstreamSelectionTotal counts each upstream pick by the
	// reason for selection: primary / retry / hedge / consensus_slot /
	// sweep. Lets operators see whether one upstream is dominating one
	// selection path (e.g. always being chosen as the hedge target).
	MetricUpstreamSelectionTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_selection_total",
		Help:      "Total upstream selections by reason (primary/retry/hedge/consensus_slot/sweep). One increment per attempt start.",
	}, []string{"project", "network", "upstream", "category", "reason", "finality"})

	// MetricUpstreamAttemptOutcomeTotal counts each upstream attempt's
	// terminal outcome. This is the canonical per-upstream-per-attempt
	// observability lens — answers "what happened with this upstream
	// for this request?".
	MetricUpstreamAttemptOutcomeTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_attempt_outcome_total",
		Help:      "Per-(upstream, method, outcome) attempt count. Outcomes: success/empty/transport_error/server_error/client_error/rate_limited/missing_data/unsupported/exec_revert/block_unavailable/breaker_open/cancelled/timeout/skipped.",
	}, []string{"project", "network", "upstream", "category", "outcome", "is_hedge", "is_retry", "finality"})

	// MetricUpstreamCreditUnitsTotal accumulates vendor credit-unit cost
	// (Alchemy compute units, QuickNode API credits, dRPC CUs, …) across
	// every physical upstream attempt — retries, hedges and consensus slots
	// included; cache hits and never-dialed attempts cost zero by
	// construction. Values are each vendor's OWN units: not normalized, not
	// comparable across vendors, not money. Per-user attribution is
	// intentionally omitted here to bound cardinality — use the
	// X-ERPC-Credits response header or trace attributes for per-user cost.
	MetricUpstreamCreditUnitsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_credit_units_total",
		Help:      "Total vendor credit units accrued by upstream attempts, per (project, network, upstream, vendor, method, finality). Vendor-owned units, not money; not comparable across vendors.",
	}, []string{"project", "network", "upstream", "vendor", "category", "finality"})

	// Policies read the same two values as `u.creditRemaining` and
	// `u.creditPace`; a series is absent exactly when those fields are.
	MetricUpstreamCreditRemaining = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_credit_remaining",
		Help:      "Credits left in the vendor account behind the upstream's creditAllowance this billing period: allowance minus account-wide credits used. Negative once the account is past its allowance. Absent without an allowance or a usage reading fresher than 30 minutes.",
	}, []string{"project", "vendor", "network", "upstream"})

	MetricUpstreamCreditPace = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "upstream_credit_pace",
		Help:      "Account-wide credits used this billing period over the creditAllowance pro-rated to now: 1.0 is on track to use exactly the allowance, above 1.0 is ahead of it. Absent without an allowance or a usage reading fresher than 30 minutes.",
	}, []string{"project", "vendor", "network", "upstream"})

	// Vendor requests saved by packing = sum(outcome="packed") - count(batch_size).
	MetricUpstreamMulticall3CallsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_multicall3_calls_total",
		Help:      "eth_calls seen by an upstream with multicall3 packing, by outcome: packed (answered by a multicall), alone (no other call to pack with), reverted/empty/failed (multicall could not answer it exactly, sent alone), ineligible (not packable, sent alone), bypassed (target in bypassContracts or learned, sent alone), canceled (attempt ended while waiting).",
	}, []string{"project", "network", "upstream", "vendor", "outcome"})

	MetricUpstreamRequestFormatTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_request_format_total",
		Help:      "Requests to an upstream with evm.requestFormat whose method has a known override shape, by outcome: rewritten (sent in the upstream's form), unreadable (a value eRPC cannot read exactly, sent unchanged), refused (the upstream's form would drop part of the request, not sent). Already-formatted requests are not counted.",
	}, []string{"project", "network", "upstream", "vendor", "category", "outcome"})

	MetricUpstreamMulticall3BatchSize = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "upstream_multicall3_batch_size",
		Help:      "eth_calls carried by each multicall3 request sent to an upstream.",
		Buckets:   []float64{2, 3, 5, 8, 13, 20, 50, 100},
	}, []string{"project", "network", "upstream", "vendor"})

	// MetricNetworkRetryAttemptTotal counts retry attempts at the
	// network scope, labeled by the reason for retry (empty_result /
	// pending_tx / retryable_error / block_unavailable / missing_data).
	MetricNetworkRetryAttemptTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_retry_attempt_total",
		Help:      "Total network-scope retry attempts by reason (empty_result/pending_tx/retryable_error/block_unavailable/missing_data).",
	}, []string{"project", "network", "category", "reason", "finality"})

	// MetricNetworkHedgeWinnerTotal counts hedge-race winners by
	// upstream. Operators use this to detect skew: is one upstream
	// consistently winning hedges (good — pick it as primary) or
	// consistently losing (bad — drop it from the pool)?
	MetricNetworkHedgeWinnerTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_hedge_winner_total",
		Help:      "Total hedge races won by upstream (the one whose response was kept).",
	}, []string{"project", "network", "upstream", "category", "finality"})

	// MetricUpstreamBreakerStateChange counts breaker state transitions
	// per upstream. Operators see frequency of open/close churn,
	// useful for debugging flapping upstreams.
	MetricUpstreamBreakerStateChange = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "upstream_breaker_state_change_total",
		Help:      "Total circuit-breaker state transitions per upstream and direction (closed_to_open/half_open_to_open/half_open_to_closed/open_to_half_open).",
	}, []string{"project", "upstream", "transition"})

	// MetricNetworkFallbackEscapeTotal counts requests that escalated to the
	// fallback tier after exhausting the routed upstreams. Expected to be zero
	// in steady state.
	MetricNetworkFallbackEscapeTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_fallback_escape_total",
		Help:      "Total number of times the per-request fallback escape hatch fired because the primary upstream set was exhausted with retryable errors.",
	}, []string{"project", "network", "category"})

	// MetricHeadRefusalTotal counts the refusal rule's outcomes for requests
	// naming a block (spec §6.4, §17): served, thin_found and thin_missing
	// (a thin-region read found or still empty or missing after its
	// retry), retried_found, retried_missing (a band read still empty or
	// missing after its retry), served_missing (eth_getBlockByNumber in the
	// head region, Latest − reorgWindow < N ≤ Latest, answered null or
	// missing: the promise broke on this instance; other methods' null can
	// be legit), future, future_after_wait (a near-future block still
	// above the ceiling after W).
	MetricHeadRefusalTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "head_refusal_total",
		Help:      "Total requests naming a block, by the refusal rule's outcome: served, thin_found and thin_missing (Firm < N <= Latest, found or still empty or missing after the retry), retried_found, retried_missing (above Latest, at most the ceiling, empty or missing after the retry), served_missing (eth_getBlockByNumber with Latest - reorgWindow < N <= Latest, null or missing after the retry; must stay 0; other methods are not counted, their null or missing-data answer can be legit), future, future_after_wait.",
	}, []string{"project", "network", "rule"})

	// MetricLogsEmptyGateTotal counts the logs gate's verdicts on empty
	// eth_getLogs answers the refusal rule would serve (spec §6.4 logs
	// gate, §17): old (the block reached the view head W or more ago:
	// served at once, unjudged), no (the pinned headers prove the range
	// has no matching log: an empty block, a zero bloom, or a bloom that
	// misses the filter once receipts proved the network's blooms; served
	// at once), trusted (the answering upstream returned an explicit empty
	// `[]`, matches integrity.checks.getLogsEmptyGate.params.trustTags, and
	// holds an undisputed canonical hash vote at or above the block; served
	// at once without probing), or, for
	// a range that may hold one, maybe_alone (the request may select no other
	// upstream, by its routing or its use-upstream selector, a split piece's
	// pin included: served at once), maybe_agreed (another holder answered it
	// empty too), maybe_found (another holder answered logs) and maybe_reasked
	// (no holder answered within W: the first upstream's second answer).
	// maybe_agreed, maybe_found and maybe_reasked are the reads that asked
	// other holders, one at a time.
	MetricLogsEmptyGateTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "logs_empty_gate_total",
		Help:      "Total empty eth_getLogs answers the logs gate judged, by verdict: old (the block reached the view head W or more ago; served unjudged), no (headers prove no matching log: an empty block, a zero bloom, or a bloom that misses the filter once receipts proved the network's blooms; served), trusted (the answering upstream returned an explicit empty [], matches integrity.checks.getLogsEmptyGate.params.trustTags, and holds an undisputed canonical hash vote at or above the block; served without probing), maybe_alone (the request may select no other upstream, by routing or use-upstream selector, split pieces included; served unconfirmed), maybe_agreed (another holder answered empty; served), maybe_found (another holder answered logs; served), maybe_reasked (no holder answered within W; the first upstream asked again and its answer served). maybe_agreed, maybe_found and maybe_reasked asked other holders one at a time, the next on an error, a null or the hedge delay. The gate runs only where integrity enables the getLogsEmptyGate check.",
	}, []string{"project", "network", "verdict"})

	// MetricHeadAskTotal counts every head Ask (spec §6.8, §17) by the
	// upstream asked, its caller and how it was met.
	MetricHeadAskTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "head_ask_total",
		Help:      "Total head Asks, by upstream asked, caller (clock, poll, refusal, settle) and outcome (fetched, shared_fresh, inflight, backoff, idle, pushed).",
	}, []string{"project", "network", "upstream", "reason", "outcome"})

	// MetricHeadMeshEventsTotal tracks Regional Redis Head Mesh broadcasts,
	// follower ingestions, follower poll skips, and automatic fallbacks.
	MetricHeadMeshEventsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "head_mesh_events_total",
		Help:      "Total regional head mesh events by network and event (published, received, follower_skip, stale_fallback, lease_error_fallback, and shadow_* comparison/skip counters).",
	}, []string{"project", "network", "event"})

	MetricHeadMeshPropagationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "head_mesh_propagation_seconds",
		Help:      "End-to-end head mesh propagation delay from publisher poll send to peer arrival, labeled by mode (active or shadow).",
		Buckets:   []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0},
	}, []string{"project", "network", "mode"})

	MetricMeshPeersActive = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "mesh_peers_active",
		Help:      "Current number of ready remote peer mesh instances visible in scope (region or global).",
	}, []string{"scope"})

	MetricMeshPeerEventsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "mesh_peer_events_total",
		Help:      "Total peer mesh lifecycle and circuit-breaker events (admitted, removed, reprobed, breaker_open, breaker_closed).",
	}, []string{"event"})

	MetricMeshTransportRequestsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "mesh_transport_requests_total",
		Help:      "Total peer mesh direct transport operations by op (push, handshake, store_get, store_put) and outcome (ok, error, timeout, dropped_queue_full, breaker_open).",
	}, []string{"op", "outcome"})

	MetricMeshTransportDurationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "mesh_transport_duration_seconds",
		Help:      "Peer mesh direct transport operation latency in seconds by op and outcome.",
		Buckets:   []float64{0.00025, 0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25},
	}, []string{"op", "outcome"})

	MetricMeshTopicMessagesTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "mesh_topic_messages_total",
		Help:      "Total peer mesh topic push messages by topic, direction (sent, received), and outcome (ok, dropped, error).",
	}, []string{"topic", "direction", "outcome"})

	MetricMeshStoreRequestsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "mesh_store_requests_total",
		Help:      "Total peer mesh pull-on-miss store requests by namespace, direction (client, server), and outcome (hit, miss, verify_failed, error).",
	}, []string{"namespace", "direction", "outcome"})

	MetricMeshStoreDurationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "mesh_store_duration_seconds",
		Help:      "Peer mesh pull-on-miss store lookup duration in seconds.",
		Buckets:   []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05},
	}, []string{"namespace", "outcome"})

	MetricTrackerHeldAnswerTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "tracker_held_answer_total",
		Help:      "Total client read requests answered directly from ChainTracker memory or peer mesh store without upstream RPCs.",
	}, []string{"project", "network", "method", "source"})

	MetricMeshHealthHintsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "mesh_health_hints_total",
		Help:      "Total peer mesh upstream health hint events by kind (cordon, head_bench, getlogs_range) and outcome (published, applied, ignored_local_fresh, ignored_quorum).",
	}, []string{"kind", "outcome"})

	// MetricFinalizedUnderQuorumTotal counts each advance of a lane's
	// served Finalized that fewer voters attested than the quorum asks of
	// the lane's voters (spec §6.4): the others' finalized tags are given
	// up, so a lone attestation decides it.
	MetricFinalizedUnderQuorumTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "finalized_under_quorum_total",
		Help:      "Total advances of a lane's served finalized block attested by fewer voters than the served-tip quorum asks, the others' finalized tags given up.",
	}, []string{"project", "network"})

	// MetricCacheExecutorAttempt counts every attempt a cache-connector
	// failsafe executor governs, keyed by the executor's identity (the
	// matchMethod / matchFinality it was configured with) and the outcome
	// the breaker saw. This is the breaker's own denominator: the
	// cache_get_* counters carry the POLICY's finality, which for a GET is
	// the first policy that matched (a finalized request also matches an
	// unfinalized policy), not the request's — so they cannot say which
	// executor a read landed on, and cannot explain why a breaker tripped.
	// project/network come from the request; the executor itself is shared
	// across both. "success" means answered in budget, not cache hit — the
	// gRPC connector returns a miss as a null-result success.
	MetricCacheExecutorAttempt = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_executor_attempt_total",
		Help:      "Per cache-connector failsafe executor attempt count by outcome. Outcomes: success/not_found/timeout/transport_error/error/breaker_open/interrupted. success = answered within budget (a null-result miss is a success here; hit/miss live in cache_get_*).",
	}, []string{"project", "network", "connector", "direction", "match_method", "match_finality", "outcome"})

	// MetricCacheExecutorBreakerStateChange is the cache-connector twin of
	// MetricUpstreamBreakerStateChange, keyed by executor identity.
	MetricCacheExecutorBreakerStateChange = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_executor_breaker_state_change_total",
		Help:      "Total circuit-breaker state transitions per cache-connector failsafe executor (closed_to_open/half_open_to_open/half_open_to_closed/open_to_half_open).",
	}, []string{"connector", "direction", "match_method", "match_finality", "transition"})

	MetricNetworkFailedRequests = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_failed_request_total",
		Help:      "Total number of failed requests for a network.",
	}, []string{"project", "network", "category", "attempt", "error", "severity", "finality", "user", "agent_name"})

	MetricNetworkSuccessfulRequests = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_successful_request_total",
		Help:      "Total number of successful requests for a network.",
	}, []string{"project", "network", "vendor", "upstream", "category", "attempt", "finality", "emptyish", "user", "agent_name"})

	MetricRateLimitsTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "rate_limits_total",
		Help:      "Unified rate limiting events (remote limits and budget decisions).",
	}, []string{"project", "network", "vendor", "upstream", "category", "finality", "user", "agent_name", "budget", "scope", "auth", "origin"})

	MetricRateLimiterBudgetMaxCount = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_budget_max_count",
		Help:      "Maximum number of requests allowed per second for a rate limiter budget (including auto-tuner).",
	}, []string{"budget", "method", "scope", "countMode"})

	MetricRateLimiterBudgetDecisionTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_budget_decision_total",
		Help:      "[DEPRECATED] Replaced by rate_limits_total. Total number of local rate-limit decisions by budget.",
	}, []string{"project", "network", "category", "finality", "user", "agent_name", "budget", "method", "scope", "decision"})

	MetricRateLimiterFailopenTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_failopen_total",
		Help:      "Total number of rate limiter fail-open events (requests allowed due to errors/timeouts).",
	}, []string{"project", "network", "user", "agent_name", "budget", "category", "reason"})

	// MetricRateLimiterStoreFailureTotal counts requests the remote store could
	// not decide, by reason (store_unavailable | store_error | admission_full |
	// limit_timeout) and what onFailure decided (allow | deny | local_allow |
	// local_deny). rate_limiter_failopen_total keeps counting the allow ones.
	MetricRateLimiterStoreFailureTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_store_failure_total",
		Help:      "Total number of rate-limit checks the remote store could not decide, by reason and onFailure decision.",
	}, []string{"budget", "reason", "decision"})

	// MetricRateLimiterRemoteInflight is a per-budget gauge of concurrent in-flight
	// remote (e.g. Redis) DoLimit calls, bounded by the admission semaphore.
	MetricRateLimiterRemoteInflight = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_remote_inflight",
		Help:      "Current number of in-flight remote rate-limit checks per budget.",
	}, []string{"budget"})

	// MetricRateLimiterRemoteAdmissionSheddedTotal counts checks that never
	// reached the remote because the per-budget admission semaphore was full.
	MetricRateLimiterRemoteAdmissionSheddedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_remote_admission_shedded_total",
		Help:      "Total number of remote rate-limit checks shed because the admission semaphore was full.",
	}, []string{"budget"})

	MetricCacheSetSuccessTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_set_success_total",
		Help:      "Total number of cache set operations.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheSetErrorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_set_error_total",
		Help:      "Total number of cache set errors.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl", "error"})

	MetricCacheSetSkippedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_set_skipped_total",
		Help:      "Total number of cache set skips.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheGetSuccessHitTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_get_success_hit_total",
		Help:      "Total number of cache get hits.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	// `reason` distinguishes a connector that genuinely had no entry
	// ("connector_miss"), one that failed or timed out ("connector_error"), an
	// entry rejected by the freshness/TTL guard ("ttl_rejected"), an entry
	// naming a block a reorg replaced ("orphaned"), and a stored
	// empty result under CacheEmptyBehaviorIgnore ("empty_result"). Without it
	// a slow or erroring cache backend is indistinguishable from a cold cache,
	// which reads as a hit-rate problem instead of a latency problem.
	MetricCacheGetSuccessMissTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_get_success_miss_total",
		Help:      "Total number of cache get misses.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl", "reason"})

	MetricCacheGetErrorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_get_error_total",
		Help:      "Total number of cache get errors.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl", "error"})

	MetricCacheGetSkippedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_get_skipped_total",
		Help:      "Total number of cache get skips (i.e. no matching policy found).",
	}, []string{"project", "network", "category"})

	MetricCacheGetAgeGuardRejectTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_get_age_guard_reject_total",
		Help:      "Total number of cached items rejected due to block timestamp age exceeding policy TTL",
	}, []string{"project", "network", "method", "connector", "policy", "ttl"})

	MetricCacheSetOriginalBytes = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_set_original_bytes_total",
		Help:      "Total number of original (uncompressed) bytes for cache set operations.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheSetCompressedBytes = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cache_set_compressed_bytes_total",
		Help:      "Total number of compressed bytes for cache set operations.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCORSRequestsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cors_requests_total",
		Help:      "Total number of CORS requests received.",
	}, []string{"project", "origin"})

	MetricCORSPreflightRequestsTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cors_preflight_requests_total",
		Help:      "Total number of CORS preflight requests received.",
	}, []string{"project", "origin"})

	MetricCORSDisallowedOriginTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "cors_disallowed_origin_total",
		Help:      "Total number of CORS requests from disallowed origins.",
	}, []string{"project", "origin"})

	MetricRistrettoCacheCurrentCost = DefineGauge(prometheus.GaugeOpts{
		Namespace: "erpc",
		Name:      "ristretto_cache_current_cost",
		Help:      "Current total cost (memory usage) of Ristretto cache.",
	}, []string{"connector"})

	MetricRistrettoCacheSetsFailedTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "ristretto_cache_sets_failed_total",
		Help:      "Total number of set operations that failed (dropped or rejected) in Ristretto cache.",
	}, []string{"connector"})

	MetricShadowResponseIdenticalTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "shadow_response_identical_total",
		Help:      "Total number of shadow upstream responses identical to the expected response.",
	}, []string{"project", "vendor", "network", "upstream", "category"})

	MetricShadowResponseMismatchTotal = DefineCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "shadow_response_mismatch_total",
		Help:      "Total number of shadow upstream responses that differ from the expected response.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "emptyish", "larger"})

	MetricShadowResponseErrorTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "shadow_response_error_total",
		Help:      "Total number of shadow upstream requests that resulted in error.",
	}, []string{"project", "vendor", "network", "upstream", "category", "error"})

	MetricShadowPresenceTransitionTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "shadow_presence_transition_total",
		Help:      "Total mirrored shadow requests classified by client-visible primary_presence -> shadow_presence (present, empty_set, absent, error) for old-vs-new evaluation.",
	}, []string{"project", "vendor", "network", "upstream", "category", "finality", "primary_presence", "shadow_presence"})

	// Authentication metrics
	MetricAuthFailedTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "auth_failed_total",
		Help:      "Total number of failed authentication attempts.",
	}, []string{"project", "network", "strategy", "reason", "agent_name"})

	MetricConsensusTotal = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_total",
		Help:      "Total number of consensus operations attempted.",
	}, []string{"project", "network", "category", "outcome", "finality", "user", "agent_name"})

	MetricConsensusMisbehaviorDetected = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_misbehavior_detected_total",
		Help:      "Total number of times an upstream returned different data (not errors) than consensus.",
	}, []string{"project", "network", "upstream", "category", "finality", "response_type", "larger_than_consensus", "user", "agent_name"})

	MetricConsensusUpstreamPunished = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_upstream_punished_total",
		Help:      "Total number of times upstreams were punished.",
	}, []string{"project", "network", "upstream", "user", "agent_name"})

	MetricConsensusShortCircuit = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_short_circuit_total",
		Help:      "Total number of consensus rounds that short-circuited.",
	}, []string{"project", "network", "category", "reason", "finality", "user", "agent_name"})

	// MetricConsensusWaitCapped counts consensus rounds resolved early
	// because maxWaitOnResult / maxWaitOnEmpty fired before every
	// participant returned. High rates indicate persistently slow
	// upstreams dragging tail latency — operators can drop those
	// upstreams or tighten the wait caps further.
	MetricConsensusWaitCapped = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_wait_capped_total",
		Help:      "Total number of consensus rounds resolved early due to MaxWaitOnResult/MaxWaitOnEmpty firing.",
	}, []string{"project", "network", "category", "trigger", "finality", "user", "agent_name"})

	MetricConsensusErrors = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_errors_total",
		Help:      "Total number of consensus errors by type.",
	}, []string{"project", "network", "category", "error", "finality", "user", "agent_name"})

	MetricConsensusUpstreamErrors = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_upstream_errors_total",
		Help:      "Total number of errors from upstreams during consensus operations.",
	}, []string{"project", "network", "upstream", "category", "finality", "response_type", "error_code", "user", "agent_name"})

	MetricConsensusPanics = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_panics_total",
		Help:      "Total number of panic recoveries in consensus.",
	}, []string{"project", "network", "category", "finality", "user", "agent_name"})

	MetricConsensusCancellations = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_cancellations_total",
		Help:      "Total number of context cancellations during consensus.",
	}, []string{"project", "network", "category", "phase", "finality", "user", "agent_name"})

	MetricNetworkEvmBlockRangeRequested = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "network_evm_block_range_requested_total",
		Help:      "Total requests observed by block-number buckets for heatmap.",
	}, []string{"project", "network", "vendor", "upstream", "category", "user", "finality", "bucket", "size"})

	// --- Custom Consensus Policies Engine (selector) ---

	// MetricConsensusCompositionWaived counts every time a requiredParticipants
	// minAgreement quota was waived because all tag-matching participants
	// returned the waived reason. The reason label is one of: missing_data (v1 —
	// every match returned ErrEndpointMissingData) or empty_outside_retention
	// (v1.1 — every match returned an empty result and the winner's block is
	// proven older than the entry's retention). A step change here is a security
	// signal, not only an availability one — alert on it.
	MetricConsensusCompositionWaived = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_composition_waived_total",
		Help:      "Times a requiredParticipants minAgreement quota was waived (all tag-matching participants returned the waived reason).",
	}, []string{"project", "network", "tag", "reason"})

	// MetricConsensusCompositionWaiverUnproven counts fail-closed empty-outside-
	// retention evaluations where the waiver could not be proven. Reason is one
	// of: no_request_block (neither the request nor the answer names a block),
	// block_unconfirmed (no upstream outside the winners returned a hash
	// lookup's answer block), block_contradicted (one did, and it disagrees),
	// no_avail_bound, no_head.
	// Mid-round deferral (round still collecting) is debug-logged, not counted.
	MetricConsensusCompositionWaiverUnproven = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_composition_waiver_unproven_total",
		Help:      "Times an empty-outside-retention waiver held the quota because proof was unavailable (fail closed).",
	}, []string{"project", "network", "reason"})

	// MetricConsensusPolicySelected counts the named consensus policy chosen by
	// the pre-round selector for each served round. Cardinality is bounded by
	// the number of named policies per network (expected <= 10). Sustained
	// non-default selection (e.g. fallback) is an alerting signal.
	MetricConsensusPolicySelected = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_policy_selected_total",
		Help:      "Named consensus policy selected by the pre-round selector per served round.",
	}, []string{"project", "network", "consensus_policy"})

	// MetricConsensusPolicyEvalFailed counts fail-closed selections split by
	// reason (timeout, throw, unknown_name). The selector falls back to the
	// strictest default policy on each of these.
	MetricConsensusPolicyEvalFailed = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_policy_eval_failed_total",
		Help:      "Consensus-policy selector evaluations that failed closed to the default policy, by reason.",
	}, []string{"project", "network", "reason"})

	// MetricConsensusPolicyFallback counts fail-closed default picks so the
	// `consensus_policy_selected_total{consensus_policy="default"}` series can
	// be split into a real `default` eval pick and a fallback (review finding).
	MetricConsensusPolicyFallback = DefineLabeledCounter(prometheus.CounterOpts{
		Namespace: "erpc",
		Name:      "consensus_policy_fallback_total",
		Help:      "Consensus-policy selections that fell back to the default policy (vs. an intentional default pick), by reason.",
	}, []string{"project", "network", "reason"})
)

var DefaultHistogramBuckets = []float64{
	0.05,
	0.5,
	5,
	30,
}

// Default bucket size for EVM block-range heatmap metrics.
// Can be tuned to 50000 or 100000 to control series cardinality.
var EvmBlockRangeBucketSize int64 = 100000

// Histogram buckets for eth_getLogs requested block-range sizes
var EvmGetLogsRangeHistogramBuckets = []float64{1, 10, 100, 500, 1000, 5000, 10000, 30000}

// CatchUpWaitHistogramBuckets are dedicated buckets for the catch-up wait
// histogram (network_data_unavailable_wait_seconds). Catch-up waits cluster at
// ~one block time, which varies by chain from sub-second (fast L2s) to ~12s
// (Ethereum mainnet), with tails when retries stack — a range the global
// request-latency buckets resolve poorly (e.g. a 10s→30s gap puts mainnet's 12s
// wait in one coarse bucket, making p95 meaningless). These ~log2 buckets bracket
// the common block times and extend past 30s so long-wait tails stay visible.
var CatchUpWaitHistogramBuckets = []float64{0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 32, 64}

// Histograms are declared here and registered by Configure, so the histogram
// label filter applies to all of them. Those that omit Buckets take whatever
// metrics.histogramBuckets resolves to; the rest carry buckets the global
// latency buckets would resolve poorly.
var (
	MetricUpstreamRequestDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "upstream_request_duration_seconds",
		Help:      "Duration of actual requests towards upstreams.",
	}, []string{"project", "vendor", "network", "upstream", "category", "composite", "finality", "user"})

	MetricNetworkRequestDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_request_duration_seconds",
		Help:      "Duration of requests for a network.",
	}, []string{"project", "network", "vendor", "upstream", "category", "finality", "user"})

	// The labels and buckets match network_request_duration_seconds so the two
	// compare series by series: the gap between them is time spent on earlier
	// failed tries, retries and eRPC itself.
	MetricNetworkAnswerDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_answer_duration_seconds",
		Help:      "Duration of the upstream try that answered a successful network request, from its send to its response; excludes earlier failed tries, and answers no upstream sent (cache hits, multiplexed copies).",
	}, []string{"project", "network", "vendor", "upstream", "category", "finality", "user"})

	// Per-request integrity latency overhead — the time a request waited on
	// integrity data-checks plus aux force-fetches (canonical header/receipts),
	// summed across attempts; excludes failover latency from rejections. Uses the
	// same config-driven buckets as the other latency metrics so its quantiles are
	// consistent and operator-tunable.
	MetricIntegrityOverhead = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "integrity_overhead_seconds",
		Help:      "Per-request latency overhead added by integrity checks (data-checks + aux force-fetches the request waited on).",
	}, []string{"project", "network", "category"})

	MetricNetworkEvmGetLogsRangeRequested = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_evm_get_logs_range_requested",
		Help:      "eth_getLogs requested block-range sizes.",
		Buckets:   EvmGetLogsRangeHistogramBuckets,
	}, []string{"project", "network", "category", "user", "finality"})

	MetricNetworkEvmTraceFilterRangeRequested = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_evm_trace_filter_range_requested",
		Help:      "trace_filter/arbtrace_filter requested block-range sizes.",
		Buckets:   EvmGetLogsRangeHistogramBuckets,
	}, []string{"project", "network", "method", "user", "finality"})

	// Same block-range distribution as MetricNetworkEvmGetLogsRangeRequested but
	// observed at the cache layer, partitioned by the connector involved and the
	// hit/miss outcome. This exposes the per-connector served/missed range shape
	// (e.g. connectors that answer wide ranges in one read vs. those that only
	// serve narrow/single-block ranges, or the wide ranges a connector misses).
	MetricCacheEvmGetLogsRange = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_evm_get_logs_range",
		Help:      "eth_getLogs block-range sizes seen at the cache layer, partitioned by connector and hit/miss outcome.",
		Buckets:   EvmGetLogsRangeHistogramBuckets,
	}, []string{"project", "network", "connector", "policy", "ttl", "outcome"})

	MetricNetworkHedgeDelaySeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_hedge_delay_seconds",
		Help:      "Hedge delay used for requests (seconds).",
		Buckets:   []float64{0.01, 0.03, 0.05, 0.2, 0.3, 0.5, 0.7, 1, 3},
	}, []string{"project", "network", "category", "finality"})

	MetricNetworkTimeoutDurationSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_timeout_duration_seconds",
		Help:      "Dynamic timeout duration computed for requests (seconds).",
		Buckets:   []float64{0.05, 0.1, 0.3, 0.5, 1, 3, 5, 10, 30},
	}, []string{"project", "network", "category", "finality"})

	// MetricNetworkDataUnavailableWaitSeconds measures the wall-clock delay
	// deliberately spent waiting for a not-yet-available block to appear (a
	// "catch-up" wait) before a retry: the block-time-relative backoff applied
	// when the requested block isn't on the upstream yet (reasons
	// block_unavailable / empty_result / missing_data — the cases that take the
	// block-time delay path in computeDelay). The duration companion to
	// network_retry_attempt_total{reason} (the count): together they show how
	// much retry latency is chain catch-up vs genuine-error failover.
	MetricNetworkDataUnavailableWaitSeconds = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "network_data_unavailable_wait_seconds",
		Help:      "Wall-clock catch-up delay before a data-not-yet-available retry, by reason (block_unavailable/empty_result/missing_data).",
		// Dedicated buckets (not the global request-latency buckets): catch-up
		// waits track per-chain block time, which the global buckets resolve poorly.
		Buckets: CatchUpWaitHistogramBuckets,
	}, []string{"project", "network", "category", "reason", "finality"})

	MetricConsensusResponsesCollected = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "consensus_responses_collected",
		Help:      "Number of responses collected before consensus decision.",
		Buckets:   prometheus.LinearBuckets(1, 1, 10),
	}, []string{"project", "network", "category", "vendors", "short_circuited", "finality", "user", "agent_name"})

	MetricConsensusAgreementCount = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "consensus_agreement_count",
		Help:      "Number of upstreams agreeing on the most common result.",
		Buckets:   prometheus.LinearBuckets(1, 1, 10),
	}, []string{"project", "network", "category", "finality", "user", "agent_name"})

	MetricConsensusDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "consensus_duration_seconds",
		Help:      "Duration of consensus operations.",
	}, []string{"project", "network", "category", "outcome", "finality", "user", "agent_name"})

	MetricConsensusPolicyEvalDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "consensus_policy_eval_duration_seconds",
		Help:      "Wall-clock duration of the pre-round consensus-policy selector evaluation (JS eval + resolution).",
	}, []string{"project", "network"})

	MetricCacheSetSuccessDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_set_success_duration_seconds",
		Help:      "Duration of cache set operations.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheSetErrorDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_set_error_duration_seconds",
		Help:      "Duration of cache set errors.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl", "error"})

	MetricCacheGetSuccessHitDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_get_success_hit_duration_seconds",
		Help:      "Duration of cache get hits.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheGetSuccessMissDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_get_success_miss_duration_seconds",
		Help:      "Duration of cache get misses.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl"})

	MetricCacheGetErrorDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "cache_get_error_duration_seconds",
		Help:      "Duration of cache get errors.",
	}, []string{"project", "network", "category", "connector", "policy", "ttl", "error"})

	// Rate limiter remote-call duration uses fine-grained sub-second buckets
	// because the whole request budget is typically <500ms — the default 0.05/0.5/5/30
	// buckets give zero useful resolution here.
	MetricRateLimiterRemoteDuration = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "rate_limiter_remote_duration_seconds",
		Help:      "Duration of remote rate-limit checks (e.g. Redis DoLimit).",
		Buckets:   []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 5},
	}, []string{"budget", "result"})

	// Upstream response result-body size in bytes (decoded, post-gzip). Use
	// for finding networks/methods that produce huge responses — the
	// dominant driver of transient heap spikes (each response goes through
	// io.Copy → bytes.Buffer.grow → sonic.Unmarshal → []byte copy, peaking
	// at ~3-4× the response size in transient allocations).
	//
	// Cardinality is intentionally tight: only network/category/finality
	// dimensions, since identifying which net+method produces fat
	// responses is the actionable question (vendor/upstream/user are
	// derivable via traffic correlation in upstream_request_total).
	//
	// Buckets are coarse on purpose — we just need order-of-magnitude
	// signal: <4 KB (header-y), 64 KB (single block), 1 MB (small logs),
	// 16 MB (heavy logs), 100 MB+ (pathological).
	MetricUpstreamResponseSizeBytes = DefineLabeledHistogram(prometheus.HistogramOpts{
		Namespace: "erpc",
		Name:      "upstream_response_size_bytes",
		Help:      "Size of the result body of upstream JSON-RPC responses in bytes (decoded post-gzip), per network/method/finality.",
		Buckets:   []float64{4096, 65536, 1048576, 16777216, 104857600},
	}, []string{"project", "network", "category", "finality"})
)

func ParseHistogramBuckets(bucketsStr string) ([]float64, error) {
	if bucketsStr == "" {
		return DefaultHistogramBuckets, nil
	}

	parts := strings.Split(bucketsStr, ",")
	buckets := make([]float64, 0, len(parts))

	for _, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return nil, err
		}
		buckets = append(buckets, value)
	}

	sort.Float64s(buckets)
	return buckets, nil
}
