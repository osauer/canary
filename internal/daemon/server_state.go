// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	brokerOpenD "github.com/osauer/canary/v5/internal/broker/opend"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/accountday"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/closeseries"
	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/fxcontrib"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/marketlines"
	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/daemon/worklist"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/logepisode"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

type breadthRuntime struct {

	// breadth runs the SPX 50-DMA breadth compute. The engine owns
	// a persisted constituent-close cache, a once-daily scheduler
	// goroutine launched from postConnectSetup, and a rolling-history
	// file the handler reads for sparkline rendering. nil before
	// installBreadthEngine.
	breadth *spx.Engine
	// breadthStarted guards breadth.Run() so the scheduler goroutine
	// only spins up after the gateway completes its first handshake.
	// postConnectSetup runs once per successful candidate, including
	// post-reconnect — this Once ensures Run() launches exactly once
	// per Server lifetime so we don't end up with parallel daily-tick
	// loops competing on refreshMu.
	breadthStarted sync.Once
	// breadthConnector is a dedicated IBKR client connection (separate
	// clientID, separate handshake, separate rate-limit budget) that
	// backs the breadth refresh's historical-bar fan-out. Carved off
	// the primary connector so breadth's ~503 historical requests don't
	// compete with interactive RPCs and the gamma option-leg fan-out
	// for the primary's 40-msg/sec and 60-historical/10-min budgets.
	// nil before postConnectSetup completes the bulk handshake, and
	// non-nil-but-dead after a gateway drop until the redial lands —
	// breadth reports "no gateway" for the affected fetches either way.
	// Read through breadthGatewayConnector, never directly: that
	// accessor is what turns a dead lane back into a live one.
	breadthConnector *ibkrlib.Connector
	// breadthConnectInFlight / breadthConnectFailStreak /
	// lastBreadthConnectAttemptAt mirror the primary lane's
	// connectInFlight / reconnectFailStreak / lastReconnectAttemptAt,
	// and exist for the same reason: the bulk lane is dialled from two
	// places that can both fire while an attempt is already running —
	// postConnectSetup on every primary (re)connect, and
	// breadthGatewayConnector on each of the ~503 fetches in a refresh
	// tick. A sync.Once used to stand in for this, which made the bulk
	// connector a once-per-PROCESS resource: a TWS socket drop killed
	// cid=16, the primary reconnected 26 s later,
	// and breadth then served "no gateway connector" for every name
	// until the daemon was restarted 7 h later. Guarded by s.mu.
	breadthConnectInFlight      bool
	breadthConnectFailStreak    int
	lastBreadthConnectAttemptAt time.Time
	// breadthLog is the bulk lane's own failure episode, for a failure beside
	// a ready primary; see breadthConnectWarnf.
	breadthLog logepisode.State

	// membersRefresher runs the daemon-internal SPX-constituent
	// refresh: daily 02:30 ET fetch from Wikipedia, startup catchup,
	// opportunistic post-rollover trigger from the breadth handler.
	// All three triggers converge on one singleflighted fetch
	// goroutine; the result is written to
	// `~/.cache/ibkr/spx-members/sp500-members.json` and pushed into
	// the breadth engine. nil when disabled by config / env, or when
	// the cache-path resolution failed at New (no $HOME / XDG).
	membersRefresher *spx.Refresher
	// membersRefresherStarted guards Run() launch so a reconnect-
	// driven second postConnectSetup doesn't spawn a duplicate
	// scheduler loop. Mirrors breadthStarted.
	membersRefresherStarted sync.Once
	// membersCachePath is captured at install so handlers reading the
	// loaded file (status renderer) don't have to re-resolve the XDG
	// path on every call. Empty when membersRefresher is nil.
	membersCachePath string
}

type alertRuntime struct {

	// alertEvidenceMu runs evidence-bound alert commits one at a time
	// (withCheckedBrokerEvidence).
	alertEvidenceMu sync.Mutex

	// alertEvidenceArms tracks, per alert source, the last unavailable arm the
	// evidence heartbeat logged, so transitions log once rather than per tick.
	alertEvidenceArmMu sync.Mutex
	alertEvidenceArms  map[rpc.AlertSource]alertEvidenceArmState
	// protectionOrderSnapshot* retains only a short-lived, complete broker
	// inventory receipt for the 30-second Protection producer heartbeat. The
	// binding includes scope, connector epoch, and Connector order-lifecycle
	// generation; any later broker order event makes the receipt ineligible.
	protectionOrderSnapshotMu     sync.Mutex
	protectionOrderSnapshotCache  protectionOrderSnapshotCache
	protectionOrderSnapshotFlight *protectionOrderSnapshotFlight
	// alertShadow is the daemon-owned source-neutral alert producer. It persists
	// lifecycle through alertEpisodes; the app dispatcher owns targets,
	// delivery attempts, badges, and service-worker transport.
	alertEpisodes *alertshadow.EpisodeRegistry
	alertShadow   *alertshadow.Composer
	// dataHealthObserveMu keeps the hottest read-only status path independent
	// from alert registry persistence. Only one detached observation may run at
	// once;
	// failures back off in memory so an unhealthy SQLite store cannot turn
	// status polling into a write storm against itself. Adjacent identical
	// samples coalesce, but semantic transitions remain ordered so an outage
	// observed before its recovery cannot disappear while a write is in flight.
	dataHealthObserveMu      sync.Mutex
	dataHealthObserveRunning bool
	dataHealthObserveStopped bool
	dataHealthObservePending map[string][]alertShadowDataHealthPending
	dataHealthObserveRetryAt map[string]time.Time
	dataHealthObserveWake    chan struct{}
	dataHealthObserveWG      sync.WaitGroup
	dataHealthObserveBackoff time.Duration
	alertShadowLoopWG        sync.WaitGroup
}

type edgeRuntime struct {
	// edgeProtection keeps the records the Edge protection link reads
	// (edge_protection_context.go).
	edgeProtection proposallog.ProtectionJournal
	// replayFetches holds the replay's broker history reads in flight.
	replayFetches replayFetchStore
	// levelFill holds the level replay's background read of five-minute
	// bars in flight.
	levelFill levelFillStore
	// edgeWake drives the single-worker, read-only Edge rebuild queue. Reads
	// never write this channel; only startup, new statement evidence, and a
	// successful gateway connection may schedule background work.
	edgeWake     chan struct{}
	edgeWorkerWG sync.WaitGroup
	edgeBusy     atomic.Bool
	edgeHealth   edgePublicationHealthCache
	// evidencePrint is the fingerprint of the statement evidence an Edge
	// review is held to (edgeProjectionFingerprint).
	evidencePrint flexstatements.Derived[string]
	// edgeOptionReadWarned is the reason of the last warning that the
	// option close read looks broken, so the same reason warns once.
	edgeOptionReadWarned atomic.Pointer[string]
	// edgeForwardTestsWarned is the last forward-test registry read failure
	// that was logged; the same failure is logged once.
	edgeForwardTestsWarned atomic.Pointer[string]
	// edgeSessionStamped is the newest US session known to have its record
	// in the Edge session stamp log; edgeSessionStampWarned is the session
	// whose failed write was last warned about.
	edgeSessionStamped     atomic.Pointer[string]
	edgeSessionStampWarned atomic.Pointer[string]
	// edgeSessionStampLooked is the newest Regime snapshot revision the
	// daemon's own loop has looked at for a session record.
	edgeSessionStampLooked atomic.Int64
	// scorecardWake drives the single-worker decision scorecard pass
	// (internal-docs/design/decision-scorecard.md): the ledger append, the
	// bounded history fetch and the evaluation the read serves.
	scorecardWake     chan struct{}
	scorecardWorkerWG sync.WaitGroup
	scorecardBusy     atomic.Bool
}

type flexRuntime struct {
	// flexFetch tracks the daily Flex statement ingestion for post-trade
	// reconciliation (internal-docs/design/post-trade-truth.md). Read-only toward
	// the broker; sanitized status only, never the token.
	flexFetch flexstatements.DailyCheck
	// retainedFlex reuses parsed, content-verified evidence for recurring reads.
	retainedFlex flexstatements.Cache
	// financing keeps the statements the lending notes and fees are read from
	// (loadFinancingStatements).
	financing flexstatements.Derived[[]flexstmt.Statement]
	// cashInterest keeps the broker's cash interest tiers read from the
	// retained statements (cash_interest_rates.go).
	cashInterest cashInterestTiersCache
	// lane serializes the daily report, Edge's paced historical ranges, the FX
	// backfill and candidate validation.
	lane flexfetch.Lane
	// fxcontrib.Backfill fetches the daily statements the FX contribution lacks.
	fxBackfill fxcontrib.Backfill
}

type regimeRuntime struct {

	// streaks persists each regime indicator's consecutive-sessions-in-band
	// tally in daemon.db. It is loaded lazily on first Tick and keeps its own
	// invalidation rules: entries persist across days and counters change only
	// on band transitions.
	streaks *regimecore.StreakStore

	// stressDecisions is the daemon.db-backed portfolio-stress evidence corpus
	// written by the five-minute evaluator.
	stressDecisions *stressDecisionJournal
	// regimeGate keeps the last measured regime gate (regime_gate.go).
	regimeGate regimeGateCache

	// regimePrewarming is set while prewarmRegimeSymbols' fan-out is in
	// flight. Surfaces via backgroundTasks() so the idle watcher defers
	// shutdown and `canary status` reflects the work — same coherence
	// guarantee breadth-spx and gamma-zero ride. Up to ~30 s of
	// gateway-slot pressure during postConnectSetup; if the user
	// autospawns the daemon and walks away, the idle watcher could
	// previously fire mid-prewarm.
	regimePrewarming atomic.Bool
	// regimeSeries memoises official daily public-rate series used by
	// regime rows. These inputs change once per
	// business day, so persisting the last good CSV across daemon restarts
	// prevents routine HTTP flaps from making credit/funding rows vanish.
	regimeSeries *regimecore.SeriesCache
	// regimeHistory memoises daily HMDS bars used as slow baselines for
	// regime rows. These values rank HYG 50-DMA, SPY 52w high fallback,
	// and USD/JPY weekly change; transient HMDS failures must not make
	// the high-impact regime surface flap between ranked and unranked.
	regimeHistory *regimecore.HistoryCache
	// regimeSnapshots is the daemon-owned, daemon.db-backed last-good regime
	// authority. All RPC, brief, rulebook, proposal, Stress, and alert reads
	// converge here; only a complete fan-out may publish into it.
	regimeSnapshots          *regimecore.SnapshotCache
	regimeProjectionRepairMu sync.Mutex
	regimeRefreshLoopWG      sync.WaitGroup
	// Stress evaluation is daemon-owned and independent of app presence and
	// decision-journal retention. Regime publications and reconnects share the
	// buffered wake; the loop drains during daemon shutdown.
	stressEvaluationWake   chan struct{}
	stressEvaluationLoopWG sync.WaitGroup
	regimeConsumerWakeMu   sync.Mutex
	regimeConsumerRevision int64
	// Successful canonical gamma publications invalidate only Regime's refresh
	// schedule and signal this capacity-one daemon-owned wake. The prior Regime
	// authority remains visible until a complete replacement publishes.
	regimeRefreshWake chan struct{}
}

type rulesRuntime struct {

	// rulesJournalMu serializes the legacy file-backed rule-transition seam;
	// daemon.db writes bypass it and commit transactionally in CoreStore.
	rulesJournalMu sync.Mutex
	// lastRules memoizes the most recent rulebook evaluation for advisory
	// preview causes (rulesPreviewTTL) and the transitions journal.
	rulesEvaluationMu       sync.Mutex
	rulesMu                 sync.Mutex
	lastRules               *rpc.RulesResult
	lastRulesAt             time.Time
	lastRulesScope          stateio.BrokerScope
	lastRulesConnector      *ibkrlib.Connector
	lastRulesConnectorEpoch uint64
	lastRulesBroker         ibkrlib.BrokerEvidenceBinding
	lastRulesBrokerCaptured bool
	rulesRefreshWake        chan struct{}
	// rulebookLiquidity paces the background 20-day volume reads rule 1
	// needs for days to exit; guarded by rulesMu on first use.
	rulebookLiquidity *rulebookLiquidityWarmer
	// rulesRegimeStage latches the bucketed regime lifecycle stage for the
	// rulebook's regime-conditional thresholds, persisted across restarts
	// in daemon.db so a bounce mid-stress cannot reset
	// thresholds to calm. The kick fields single-flight the async refresh.
	rulesRegimeStageMu    sync.Mutex
	rulesRegimeStage      rulesRegimeStageState
	rulesRegimeKickAt     time.Time
	rulesRegimeKickBusy   atomic.Bool
	rulebookRefreshLoopWG sync.WaitGroup
}

type gatewayRuntime struct {
	gatewayDiagnosticsMu sync.Mutex
	// gatewaySetup is the session's last settings read, for the status row.
	gatewaySetup gatewaySetupStore
	// marketDataMemory carries the retired connector's entitlement memory to its
	// successor so a reconnect does not re-probe a known gap at warning level.
	// Guarded by mu.
	marketDataMemory ibkrlib.MarketDataMemory
	// entitlementGapsLoaded is set once loadEntitlementGaps has run. Guarded by mu.
	entitlementGapsLoaded bool
	lastConnectError      string
	gatewayLog            logepisode.State
	gatewaySchedule       gatewaySchedule
	// gatewaySessionNotStarted holds the open gateway incident at attention
	// once a Gateway answered without its session starting.
	gatewaySessionNotStarted atomic.Bool
	// farmTransitions writes each data-farm transition once across the
	// primary and bulk lanes, which both receive every TWS farm notice.
	farmTransitions ibkrlib.FarmTransitionLog
	// lastEndpointResolvedSig avoids repeating unchanged endpoint diagnostics.
	lastEndpointResolvedSig string
	// lastHandshakeFailedPort is the discovered port whose listener accepted
	// TCP but never completed the IBKR handshake in the most recent connect
	// cycle: an app at its login screen after the other app took the one
	// login. The next rediscovery tries it last so a healthy alternate is not
	// kept waiting behind its handshake budget. Zero once a handshake succeeds.
	lastHandshakeFailedPort int
	// lastMultiListenerSig dedupes the one-time warning that two local IBKR
	// API listeners answered the probe.
	lastMultiListenerSig string
	// lastPortRejection is the listener that accepted TCP and ended the
	// connection before the API handshake in the most recent connect cycle:
	// the evidence behind the port_rejecting status phase. It is current
	// only while lastConnectError still equals lastPortRejectionHint; a
	// verdict of any other kind, or a cleared error, supersedes it without
	// touching these fields, and a completed handshake clears them.
	lastPortRejection     *discover.RejectedListener
	lastPortRejectionHint string
	// connectInFlight is true while a connect attempt (initial or reconnect)
	// is running its handshake. triggerReconnect refuses to fire while this
	// is set so a stream of `canary status` calls during a wedged-gateway
	// recovery doesn't pile up parallel connect goroutines.
	connectInFlight bool
	// reconnectFailStreak / lastReconnectAttemptAt drive the reconnect
	// backoff (reconnectAllowed / reconnectBackoff). The streak counts
	// consecutive failed reconnect cycles; it is bumped in reconnectFlow on
	// a failed cycle and reset to 0 by postConnectSetup on a successful
	// handshake. lastReconnectAttemptAt is stamped when triggerReconnect
	// claims the in-flight slot (start of attempt). Both guarded by s.mu.
	reconnectFailStreak    int
	lastReconnectAttemptAt time.Time
	// gatewayApp classifies a refused local dial by the IBKR app process
	// list and paces the reconnect gate accordingly (gateway_app_watch.go).
	gatewayApp gatewayAppWatch
	// maintenanceWindows is the parsed broker reset schedule applied to
	// every connector this server constructs; see resolveMaintenanceWindows.
	maintenanceWindows []ibkrlib.MaintenanceWindow
	gatewayRestart     gatewayRestartMonitor
	// reviewedTerminalHeld is the last held-stock set that matched reviewed
	// terminal evidence exactly, carried to each new connector so it never
	// probes those stocks after a reconnect. See reviewed_terminal_holdings.go.
	reviewedTerminalMu    sync.Mutex
	reviewedTerminalHeld  map[string]ibkrlib.ReviewedTerminalStock
	reviewedTerminalKnown bool
	// answerPath remembers, per connection lane, when a history stall was
	// last redialled.
	answerPath answerPathSupervisor
	// postConnectSetupDone latches true at the end of the first
	// successful postConnectSetup. Gates the Connected field of
	// handleStatusHealth so an `canary status` that lands between
	// `c.ready=true` (set asynchronously by the connection read loop
	// in pkg/ibkr) and postConnectSetup finishing its synchronous
	// prewarm sentinel-setting reports Connected=false (the CLI keeps
	// polling) rather than Connected=true with empty BackgroundTasks.
	// Without this latch, the FIRST status after restart could miss
	// the imminent gamma-zero / breadth-spx / regime-prewarm work —
	// the daemon is technically handshaken but not yet ready to
	// publish its full background-task surface.
	//
	// Latched true once and not reset on reconnect: subsequent
	// reconnects reuse the same prewarm machinery (Once-guarded), so
	// the daemon never re-enters a "starting up" state from the
	// user's point of view. A daemon panic during postConnectSetup
	// crashes the process (no recover at that level), so the flag
	// never stays false forever in practice.
	postConnectSetupDone atomic.Bool
	// attempterFactory builds a connectAttempter for a candidate endpoint
	// during the failover loop. Production uses buildAttempter (which
	// wraps newConnector). Tests override this to inject a fake that
	// decides per-port whether the handshake "succeeds." Set by New;
	// callers that construct *Server directly (legacy tests) get a nil
	// factory and must either assign it themselves or only exercise
	// code paths that don't connect.
	attempterFactory func(discover.Endpoint) connectAttempter
}

type opendRuntime struct {
	// opend is the daemon's broker under kind opend, nil under IBKR. It is set at
	// construction and never replaced: the client redials on its own.
	opend             *brokerOpenD.Adapter
	opendWasReady     atomic.Bool
	opendVerdictPhase atomic.Value
	opendBudget       opendLineBudget
}

type brokerWriteRuntime struct {
	// deskAuthorityMu fences controller changes against the final broker byte.
	deskAuthorityMu sync.RWMutex
	// deskExecutionMu serializes the execution journal's check-then-append.
	deskExecutionMu sync.Mutex
	// brokerWriteMu serializes the check-then-act sections of every broker
	// write entry point (proposal submit and order place/modify). These are
	// seconds-long, low-frequency operations;
	// serialization is the correctness tool against double-submit TOCTOU
	// races, not a throughput concern. Cancel stays outside so a protective
	// cancel is never queued behind a longer placement flow.
	brokerWriteMu sync.Mutex
	// reduceRechecked holds the reviewed basket tokens whose leg was checked
	// again, by token ID with the review's expiry; used under brokerWriteMu
	// (spendReviewedToken). None of them places an order any more.
	reduceRechecked map[string]time.Time
	// reduceTries are the tokens of the earlier tries of the basket leg that is
	// being placed now; set and cleared under brokerWriteMu (reduceRecheckLeg).
	reduceTries []string
	// automaticGrant names the one proposal the pre-authorised scheduler is
	// submitting right now; it is set and cleared under brokerWriteMu and is
	// what lets the write gate accept the daemon-preauthorised origin.
	automaticGrant atomic.Pointer[automaticWriteGrant]
	// deskExecutionGrant names the one proposal Desk's controller is sending
	// under the standing mandate right now, with the mandate's fence; set and
	// cleared under brokerWriteMu, it lets the write gate accept the
	// desk-automatic origin (desk_execution_submit.go).
	deskExecutionGrant atomic.Pointer[deskExecutionGrant]
	// queuedGrant names the one queued authorisation the executor is sending
	// right now, under brokerWriteMu; it lets the write gate accept the
	// daemon-owner-queued origin.
	queuedGrant atomic.Pointer[queuedWriteGrant]
	// protectiveStopGuardGrant names the one order the protective stop guard
	// is cancelling or shrinking right now, or the one stop that is being put
	// back, under brokerWriteMu; it lets the write gate accept the
	// daemon-protective-guard origin for that order.
	protectiveStopGuardGrant atomic.Pointer[protectiveStopGuardWriteGrant]
	// stopRestoresHeld keeps a stop changed for a basket leg away while the leg
	// may still have another turn; used under brokerWriteMu.
	stopRestoresHeld bool
	// protectiveStopGuardMu guards protectiveStopGuard, the guard's settle
	// clock and once-per-reason log memory.
	protectiveStopGuardMu sync.Mutex
	protectiveStopGuard   protectiveStopGuardState
	// reduceDedupeMu guards reduceDedupe, the short-TTL replay cache keyed by
	// a reduce submit's request_ref, so a double-tap or client retry replays
	// the recorded result and never sends a reduction or a basket twice.
	reduceDedupeMu sync.Mutex
	reduceDedupe   map[string]reduceDedupeEntry
}

type orderRuntime struct {
	// brokerPermissions keeps IBKR's trading permission per product class
	// as the broker's previews showed it (broker_permissions.go).
	brokerPermissions        brokerPermissionStore
	orderLifecycleHandlersMu sync.Mutex
	orderLifecycleHandlers   map[*ibkrlib.Connector]*orderLifecycleJournalBinding
	// orderEndpointLogged remembers, per order and socket, that the daemon
	// has said it manages an order through another socket than the one it
	// was placed through (logOrderEndpointDifference).
	orderEndpointLogged sync.Map
	// withdrawalRefused is, per entry whose stop the broker refused, why its
	// withdrawal last failed (withdrawUnprotectedEntries).
	withdrawalRefused sync.Map
	// orderLifecyclePersistenceFailures advances whenever a broker lifecycle
	// callback could not be committed to daemon authority. While uncertain is
	// set, journal-derived Protection and Order Integrity negatives fail
	// closed. Only a complete, stable broker reconciliation may clear it.
	orderLifecyclePersistenceFailures  atomic.Uint64
	orderLifecyclePersistenceUncertain atomic.Bool
	// orderJournal is the durable audit log for order intents and broker
	// lifecycle events. It is installed before order writes exist so status
	// and later handlers share one state primitive.
	orderJournal *orderbook.OrderJournalStore
	orderReads   orderbook.OrderReadCache
	// stopChangeReports hears the broker's order reports while one of Canary's
	// own stops is changed for a sale (placeAfterStopChange); nil otherwise.
	stopChangeReports atomic.Pointer[orderbook.ReportWatch]
	// strategyLineage is a read-through cache of durable submitted group
	// drafts. Position polling uses it to detect broken leg ratios without
	// rereading the complete order journal on every refresh.
	strategyLineageMu                sync.Mutex
	strategyLineageLoaded            bool
	strategyLineage                  map[string]rpc.StrategyOrderDraft
	openOrderSnapshotProtocolTimeout time.Duration
	// orderReconcileLoopStarted gates the standing reconcile sweep to one
	// goroutine per Server lifetime across reconnect-driven
	// postConnectSetup re-runs.
	orderReconcileLoopStarted sync.Once
	// orderStaging owns the staging switch, the account staging is tied to
	// and the staged orders (order_staging.go).
	orderStaging *orderStagingStore
	// orderLimitsNLV is the latest current account reading the order cap
	// in force scales with ([order_limits], order_limits.go).
	orderLimitsNLV orderLimitsNLVState
	// orderTokens signs single-use preview tokens bound to daemon.db's
	// authority generation. A token records previewed intent and evidence;
	// submit and stage gates still re-verify trading status, pins, limits,
	// freeze state and route continuity before any broker frame is written.
	orderTokens *orderTokenSigner
	// decisions appends proposal preview, prepare and submit decisions to
	// events.jsonl beside daemon.db; nil records nothing.
	decisions *decisionLog
}

type marketCacheRuntime struct {
	marketTapeCollecting atomic.Bool
	// chainRecorder is the option-chain recorder's store and run state; it
	// stays idle unless chains.recorder.enabled is set.
	chainRecorder           chainRecorderRuntime
	marketTapeArchiveFailed atomic.Bool
	// marketRead answers market.read callers from one recent read.
	marketRead marketReadCache
	dataHealth datahealth.Ledger
	// dataHealthLoopWG joins the worker that checks the data sources.
	dataHealthLoopWG sync.WaitGroup
	// charts is what chart history remembers between reads.
	charts charthistory.Cache
	// marketLoopWG joins the background readers of market data.
	marketLoopWG  sync.WaitGroup
	lendingMarket lendingMarketCache
	shortInterest shortInterestCache
	// minTickByConID caches broker-reported minimum price increments per
	// contract (see resolveContractMinTick).
	minTickMu      sync.Mutex
	minTickByConID map[int]float64
	// fxRates keeps last-known-good BASE-per-CCY exchange rates so one
	// failed FX snapshot quote cannot strip base-currency decoration from
	// a single positions/account response (see
	// repairCurrencyLedgerFXRatesCached in fx_cache.go).
	fxRates *fxrates.Cache
	// reconFX holds live quotes for the reconciliation sample; see recon_fx_quote.go.
	reconFX reconFXQuoteCache
	// addContracts keeps option discovery's contract and chain lookups for
	// the trading day (add_contract_cache.go).
	addContracts addContractCache
	// subs owns refcounted market-data subscriptions shared between the
	// streaming quote handler, the snapshot quote handler, and any MCP
	// resource subscribers. Initialized in New (depends only on Server's
	// own pointer for the connector lookup).
	subs *marketlines.Manager
	// quotes.ExpiryIVCache memoises per-(symbol, expiry) ATM IV so a fresh
	// chain read for SYM (optionchain) reuses results from earlier calls
	// within the TTL window. The first call pays the per-expiry
	// subscribe cost; subsequent calls are near-instant.
	expiryIVs *quotes.ExpiryIVCache
	// chains reads option chains; see installChains.
	chains optionchain.Source
	// quoteLiquidity memoises 20-day average volume / dollar volume derived
	// from daily bars. Quote/watch can poll frequently, so this keeps the
	// hard liquidity gate cheap after the first snapshot.
	quoteLiquidity *quotes.LiquidityCache
	// quoteHistory memoises the daily bars behind closed-market quote context
	// per contract until the market's next close.
	quoteHistory *quotes.HistoryCache
	// marketDataWitnessAt is the last successful broker price observation.
	// It lets status distinguish a missing informational farm notice from a
	// failed quote path without treating the witness as durable entitlement.
	marketDataWitnessAt atomic.Int64
	// prevCloses memoises per-symbol previous-session close (tick 9)
	// so the positions handler can render daily-change deltas without
	// re-subscribing on every invocation. The first `canary positions`
	// call after daemon startup pre-warms; later calls are instant.
	prevCloses *quotes.PrevCloseCache
	// optionStockQuotes keeps the last off-hours price the positions read
	// took for each option-only underlying (option_value_at_stock.go).
	optionStockQuotes optionStockQuoteCache
	// classifications memoises the broker's business classification of
	// held stock contracts for one connector session.
	classifications *holdings.ClassificationCache[ibkrlib.ConnectorSessionBinding]
	// greeks memoises per-option model-computation Greeks so the
	// positions handler doesn't re-subscribe to each option leg on
	// every invocation. Short TTL (60 s) because Greeks shift with
	// spot, but long enough to make back-to-back calls free.
	greeks *quotes.GreeksCache
	// contractStore persists symbol→conID resolutions across daemon
	// restarts. IBKR caps reqContractDetails at ~50 per 10 minutes
	// per ACCOUNT (the per-clientID isolation breadthConnector enables
	// doesn't help here — the cap is upstream); every restart that
	// re-resolves the 503 SPX members from scratch pays that bucket
	// over and over. The store loads at postConnectSetup and seeds
	// both connectors, takes theirs every minute + on Stop. Reconstitution
	// is handled via a members-hash field on the file: stale members
	// get pruned at load when the current member list differs from
	// the cached one. nil only on the rare path where
	// DefaultContractStoreDir returns an error (no HOME / XDG_CACHE
	// set) — the daemon continues without persistence in that case.
	contractStore *ibkrlib.ContractStore
	// contractCacheLoaded records what Load() returned so both
	// connectors can be seeded from the same set without double disk
	// reads. Written once in postConnectSetup before the primary
	// connector ready signal, read by breadthConnectFlow (through
	// seedConnectorFromCache) when the bulk lane comes up. nil before load, possibly empty map after.
	contractCacheLoaded map[string]ibkrlib.ContractDetailsLite
	// contractCacheSaveStarted gates the background save loop to
	// exactly once per Server lifetime, mirroring breadthStarted.
	// postConnectSetup re-runs on each
	// reconnect; without the Once a second postConnectSetup would
	// spawn a duplicate save goroutine racing the first.
	contractCacheSaveStarted sync.Once
	marketEvents             *marketevents.Cache
}

type accountRuntime struct {
	// accountSnapshots owns the short-lived, request-authored account summary
	// shared by Rulebook, Stress, brief, app, and CLI reads. Its zero value is
	// ready for use; connector session and broker scope are part of every key.
	accountSnapshots accountSnapshotAuthority
	cashLedger       cashLedgerAuthority
	// dailyPnLObservations keeps an observed same-session feed failure visible
	// after the close until a newer valid frame proves recovery.
	dailyPnLObservations accountday.Feed
	// fillQuotes retains the quote at every fill Canary places or observes and
	// polls the account's executions; nil until daemon.db is bound.
	fillQuotes *fillquotes.Store[*orderPreviewBrokerAuthority]
	// fillQuoteRead and fillQuoteFXRead replace the broker reads for a captured
	// fill in tests.
	fillQuoteRead   func(context.Context, rpc.ContractParams, time.Duration) (fillquotes.Read, error)
	fillQuoteFXRead func(context.Context, string) (base string, rate *float64, source, reason string)
	// dailyPnLCloseCaptures pins each scope's account Daily P&L at the
	// official close, the only figure that may serve as the last completed
	// session's result.
	dailyPnLCloseCaptures accountday.Closes
	// accountIntraday records each session's net liquidation for display.
	accountIntraday accountday.Samples
	// pushDeliveryProof retains the app host's latest Web Push delivery
	// proof; the daemon itself never sends a push.
	pushDeliveryProof pushDeliveryProofAuthority
	// cashSweepB is the cash sweep's read-only bond support: the bond
	// directory and TreasuryDirect's bill list (bond_directory.go).
	cashSweepB cashSweepBonds
	// cashPolicyCache keeps the cash settings facts' live inputs briefly;
	// cashPolicyBookForTest replaces them.
	cashPolicyCache cashPolicyBookCache
}

type policyRuntime struct {
	// platformSettings persists daemon-owned runtime preferences. Gateway,
	// account, trading mode, and build capability stay config/build owned;
	// this store only carries settings the operator may edit at runtime.
	platformSettings    *platformSettingsStore
	protectionPolicies  *protectionPolicyManager
	rulebookPolicies    *rulebookPolicyManager
	opportunityPolicies *opportunityPolicyManager
	// riskPolicies loads the operator's risk constitution
	// (risk-policy.toml), including [order_limits] and staged-order caps;
	// riskCapital owns the cash-flow-adjusted peak, drawdown latch, capital
	// events, overrides, and cadence records. Both gate order preview,
	// admission, and the physical wire guard.
	riskPolicies *riskPolicyManager
	riskCapital  *riskcapital.Store
	// nudges owns only opaque governance occurrence state. Eligibility remains
	// a pure projection over risk/recon/capital/pin authorities.
	nudges *riskcapital.NudgeStore
	// ensurePolicyFiles runs the policy-file ensure step at Start.
	ensurePolicyFiles bool
	// configIssues are the parts of config.toml that could not be read and
	// run on Canary's defaults; configIssuesAt is when they were read.
	configIssuesMu sync.Mutex
	configIssues   []config.Issue
	configIssuesAt time.Time
}

type engineRuntime struct {
	// proposalOutcomes is the append-only measurement book for protection
	// proposals. It records submitted/fill/mark evidence keyed to proposal
	// identity and order-journal refs without storing raw preview tokens.
	proposalOutcomes *proposallog.Outcomes
	tradeProposals   *proposalEngine
	opportunities    *opportunityEngine
	// mandateHistory holds the decision-grade daily closes and
	// mandateVerdicts the kept mandate verdict (mandate_history.go,
	// mandate_verdict.go).
	mandateHistory  closeseries.Store
	mandateVerdicts mandateVerdictCache
	// coreTargets keeps every registered strategy's frozen monthly decisions
	// and contract pins (strategy_target.go, core_resolve.go).
	coreTargets coreTargetStore
	// reconMu serializes report-content mutations with report-backed human
	// and automatic reconcile appends so a report id cannot race a new
	// declaration or dismissal.
	reconMu sync.Mutex
	// reconEvaluations is the last report the automatic extension judged
	// (recon_auto_extend.go).
	reconEvaluations reconEvaluationRecord
	// mandateStatus is when the mandate verdict's status last changed
	// (mandate_status.go).
	mandateStatus mandateStatusClock
	// mandateEpisode keeps the last breach episode the reduction opened, for
	// the arming hold (desk_authority.go).
	mandateEpisode       mandateEpisodeClock
	proposalsStarted     sync.Once
	opportunitiesStarted sync.Once
}

type setupRuntime struct {
	setupProfiles setuprecord.Bars
	setupCoverage setuprecord.Coverage
	// setupCoverageDB replaces daemon.db behind the coverage in tests.
	setupCoverageDB setuprecord.CoverageStore
	// setupResolutions remembers exact setup underlyings per broker session.
	setupResolutions setupResolutionCache
	// setupMarkouts schedules and captures post-fill entry markouts for
	// Canary-placed preview-path fills; nil until daemon.db is bound.
	setupMarkouts *setupMarkoutRuntime
}

type earningsRuntime struct {
	// earnings backs the trading rulebook's catalyst rules (6-8); LKG cache,
	// async refresh only — never fetched on a snapshot or preview path.
	earnings *earnings.Cache
	// releases reads the published list of past releases: the expected window
	// of a name without a current published date. Async refresh only, too.
	releases *earnings.ReleaseList
	// earningsTerminal is exact-contract, provenance-bound terminal issuer
	// evidence loaded from daemon.db. An optional operator file can update the
	// SQLite authority at startup; symbol text alone never grants an exemption.
	earningsTerminal *earnings.TerminalStore
}

type storageRuntime struct {
	// CoreStore is the daemon's sole live persistence authority. New resolves
	// its path but never opens it: only the Start winner may touch daemon.db,
	// after both the socket-specific instance lock and state-root persistence
	// lock have been acquired.
	macro            *macroCache
	macroLoopWG      sync.WaitGroup
	watchlistMu      sync.Mutex
	holdingLocksMu   sync.Mutex
	coreStorePath    string
	coreStorePathErr error
	// productionStateDatabase distinguishes the XDG authority from isolated
	// test/offline databases. Only production enforces the v2-to-v3 bridge.
	productionStateDatabase bool
	disableMacroSources     bool
	persistenceLock         *persistenceLock
	// outsideOpeners names other processes holding daemon.db open
	// (outside_sqlite_opener.go).
	outsideOpeners outsideOpenerWatch
	// unsavedOnce guards what the stop saves before the store closes.
	unsavedOnce        sync.Once
	authorityCloseOnce sync.Once
	authorityCloseErr  error
	retentionLoopWG    sync.WaitGroup
	// workLog keeps the hourly readings the work list subtracts; set once
	// before the daemon accepts requests (handlers_status.go).
	workLog *worklist.Log
}

type displayRuntime struct {
	displayMu       sync.Mutex
	displayStopping bool
	displayRuns     map[*displayRun]struct{}
}

type simulatorRuntime struct {
	// simulator marks a daemon started for the TWS simulator (Options);
	// simulatorReconcile records its one reconcile event.
	simulator          bool
	simulatorShowcase  bool
	simulatorReconcile sync.Once
	// regimeDriven says a scenario drives the regime's inputs through the
	// simulator's quotes and bars, so a simulated daemon latches no stage of
	// its own: none until the real projection reads one, and none over a
	// stage that projection holds or raises through an outage. A scenario
	// sets it before the broker answers the first handshake.
	regimeDriven atomic.Bool
}
