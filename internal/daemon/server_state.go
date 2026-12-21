// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v4/internal/breadth/spx"
	"github.com/osauer/canary/v4/internal/logepisode"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

type gammaRuntime struct {

	// zeroGamma holds the served dealer zero-gamma last-good plus any RTH
	// soft-TTL refresh running behind it, per scope and NY session key. The
	// compute is a multi-minute fan-out across hundreds of option legs; this
	// cache singleflights concurrent callers and outlives any single RPC ctx so
	// a client disconnect mid-compute doesn't kill work other pollers need.
	zeroGamma *gammaZeroCache
	// gammaOI persists per-contract option open interest observed by the gamma
	// collector. Missing OI refreshes never write through this store; only live
	// tick-101 observations update it, so pre-market/RTH recalcs can carry a
	// known OI state without zero-substituting unknowns.
	gammaOI *gammaOpenInterestStore
	// gammaGrids persists the last successful classed expiry/strike grid
	// per underlying so the gamma compute can ride out sec-def farm
	// outages on a recent prior grid instead of losing the SPX canonical
	// signal for the session (IBKR code 2157).
	gammaGrids *expiryGridStore
	// gammaStreaks holds one failure streak per gamma log key (string to
	// *logepisode.State); see gammaServerLog.
	gammaStreaks sync.Map
	// gammaStarted guards the boot-time prewarm so it only fires once
	// per Server lifetime. postConnectSetup runs once per successful
	// candidate (including post-reconnect), so without this Once a
	// reconnect-driven second postConnectSetup would re-kick a fresh
	// gamma compute on top of the cached one, doubling gateway slot
	// pressure for no benefit (the soft-TTL refresh in kickOrJoin
	// already keeps the cache from going stale).
	gammaStarted sync.Once
	// gammaRefreshStarted guards the active-session refresh loop. The loop
	// wakes at a short cadence but delegates actual compute decisions to the
	// gamma cache's session-aware soft TTL, so it does not duplicate in-flight
	// forced/user computations.
	gammaRefreshStarted sync.Once
}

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
	alertEpisodes *alertEpisodeRegistry
	alertShadow   *alertShadowComposer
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
	edgeProtection edgeProtectionJournal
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
	flexFetch flexFetchState
	// retainedFlex reuses parsed, content-verified evidence for recurring reads.
	retainedFlex retainedFlexCache
	// cashInterest keeps the broker's cash interest tiers read from the
	// retained statements (cash_interest_rates.go).
	cashInterest cashInterestTiersCache
	// flexBrokerMu serializes the daily report and Edge's paced historical
	// ranges. IBKR applies the Flex Web Service limit above Canary's query
	// identities, so separate workers must still share one request lane.
	flexBrokerMu    sync.Mutex
	flexNextRequest time.Time
	fxMu            sync.Mutex
	fxRunning       bool
	fxWorker        bool
	fxWake          chan struct{}
	fxReason        string
}

type regimeRuntime struct {

	// streaks persists each regime indicator's consecutive-sessions-in-band
	// tally in daemon.db. It is loaded lazily on first Tick and keeps its own
	// invalidation rules: entries persist across days and counters change only
	// on band transitions. The path-backed form exists only for legacy import
	// and isolated unit tests.
	streaks *StreakStore

	// regimeDecisions appends typed regime lifecycle events to daemon.db for
	// threshold calibration. Its path-backed form exists only for legacy import
	// and isolated unit tests; journaling remains best-effort and never fails a
	// snapshot.
	regimeDecisions *regimeDecisionJournal

	// stressDecisions is the daemon.db-backed portfolio-stress evidence corpus
	// written by the brief hook and the five-minute cadence loop. Its path-backed
	// form has the same legacy import/test-only contract as regimeDecisions.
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
	regimeSeries *regimeSeriesCache
	// regimeHistory memoises daily HMDS bars used as slow baselines for
	// regime rows. These values rank HYG 50-DMA, SPY 52w high fallback,
	// and USD/JPY weekly change; transient HMDS failures must not make
	// the high-impact regime surface flap between ranked and unranked.
	regimeHistory *regimeHistoryCache
	// regimeSnapshots is the daemon-owned, daemon.db-backed last-good regime
	// authority. All RPC, brief, rulebook, proposal, Stress, and alert reads
	// converge here; only a complete fan-out may publish into it.
	regimeSnapshots          *regimeSnapshotCache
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
	// daemon.db writes bypass it and commit transactionally in coreStore.
	rulesJournalMu sync.Mutex
	// lastRules memoizes the most recent rulebook evaluation for advisory
	// preview causes (rulesPreviewTTL) and the transitions journal.
	rulesEvaluationMu       sync.Mutex
	rulesMu                 sync.Mutex
	lastRules               *rpc.RulesResult
	lastRulesAt             time.Time
	lastRulesScope          brokerStateScope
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
	// (rules-regime-stage.json) so a bounce mid-stress cannot reset
	// thresholds to calm. The kick fields single-flight the async refresh.
	rulesRegimeStageMu     sync.Mutex
	rulesRegimeStage       rulesRegimeStageState
	rulesRegimeStageLoaded bool
	rulesRegimeKickAt      time.Time
	rulesRegimeKickBusy    atomic.Bool
	rulebookRefreshLoopWG  sync.WaitGroup
}
