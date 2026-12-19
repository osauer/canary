// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osauer/canary/v4/pkg/futu"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"

	"github.com/osauer/canary/v4/internal/breadth/spx"
	"github.com/osauer/canary/v4/internal/broker"
	brokerIBKR "github.com/osauer/canary/v4/internal/broker/ibkr"
	brokerOpenD "github.com/osauer/canary/v4/internal/broker/opend"
	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/dial"
	"github.com/osauer/canary/v4/internal/discover"
	"github.com/osauer/canary/v4/internal/logepisode"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

// maxFrameBytes caps each newline-delimited JSON-RPC request the daemon will
// read from a single Unix-socket peer. Bound is generous (1 MiB) — every
// real CLI/MCP request is well under 10 KiB; the cap exists to prevent a
// hostile or buggy client from OOM'ing the daemon by sending a long
// newline-free byte stream that bufio.ReadBytes would otherwise grow into.
const maxFrameBytes = 1 << 20

// errFrameTooLarge is the sentinel returned by readBoundedLine when a peer
// sends more than maxFrameBytes without a terminating newline. The serve
// loop converts it to a CodeBadRequest response and closes the connection
// (we may be mid-frame and can't resync safely).
var errFrameTooLarge = fmt.Errorf("request frame exceeds %d bytes", maxFrameBytes)

// handshakeWatchdogDelay bounds how long the daemon waits for the IBKR
// handshake to complete before publishing a degraded-state hint to
// lastConnectError. pkg/ibkr's per-attempt budget is 10s; 12s is just past
// that so a healthy attempt always lands first, and a wedged gateway
// surfaces a verdict to `canary status` well inside its 25s budget.
const handshakeWatchdogDelay = 12 * time.Second

// perCandidateConnectBudget is the hard cap on one candidate's connect+
// handshake before the failover loop moves on. pkg/ibkr's plain-handshake
// path is bounded internally (~20s for 2 attempts), but its TLS-fallback
// retry uses tls.Conn.HandshakeContext — which only ends when ctx is
// cancelled. Against a host that accepts TCP but never replies to
// ClientHello (e.g. an IB Gateway that's stuck mid-startup, or any
// non-TLS listener), the retry hangs indefinitely and failover never
// advances. This deadline guarantees the loop reaches the alternate
// within a bounded time even in the worst case. 25s matches the
// `canary status` budget so a fresh status invocation triggers one full
// candidate attempt; the next status invocation sees the failover result.
//
// `var` (not const) so tests can drop it to milliseconds to exercise
// the deadline branch without sleeping for real.
var perCandidateConnectBudget = 25 * time.Second

// Server is the daemon process state.
type Server struct {
	// routes is the unary method table, built on first dispatch (routes.go).
	routesOnce sync.Once
	routes     map[string]route

	gatewayDiagnosticsMu sync.Mutex
	// gatewaySetup is the session's last settings read, for the status row.
	gatewaySetup gatewaySetupStore
	// deskAuthorityMu fences controller changes against the final broker byte.
	deskAuthorityMu sync.RWMutex
	// deskExecutionMu serializes the execution journal's check-then-append.
	deskExecutionMu         sync.Mutex
	stockAddEvidenceForTest func(context.Context, rpc.AddParams) (stockAddEvidence, error)
	marketTapeCollecting    atomic.Bool
	// chainRecorder is the option-chain recorder's store and run state; it
	// stays idle unless chains.recorder.enabled is set.
	chainRecorder           chainRecorderRuntime
	marketTapeArchiveFailed atomic.Bool
	// marketRead answers market.read callers from one recent read.
	marketRead marketReadCache

	dataHealth    dataHealthState
	marketData    marketDataCache
	lendingMarket lendingMarketCache
	shortInterest shortInterestCache
	setupProfiles setupProfileCache
	setupCoverage setupCoverageRecorder
	cfg           *config.Resolved
	// opend is the daemon's broker under kind opend, nil under IBKR. It is set at
	// construction and never replaced: the client redials on its own.
	opend             *brokerOpenD.Adapter
	opendWasReady     atomic.Bool
	opendVerdictPhase atomic.Value
	opendBudget       opendLineBudget
	socketPath        string
	startedAt         time.Time
	version           string
	now               func() time.Time
	// setupSourceForTest replaces the gateway connector behind setup
	// evaluations; nil reads the live connector.
	setupSourceForTest setupBarSource
	// setupResolutions remembers exact setup underlyings per broker session.
	setupResolutions setupResolutionCache
	// backendLink overrides the connector's TWS-to-IBKR link report for tests;
	// nil reads the current connector.
	backendLink func() ibkrlib.BackendLinkReport
	// historicalFarmOutage overrides the connector's announced bar-farm
	// outage for tests; nil reads the current connector.
	historicalFarmOutage func() bool
	// marketDataMemory carries the retired connector's entitlement memory to its
	// successor so a reconnect does not re-probe a known gap at warning level.
	// Guarded by mu.
	marketDataMemory ibkrlib.MarketDataMemory
	// entitlementGapsLoaded is set once loadEntitlementGaps has run. Guarded by mu.
	entitlementGapsLoaded bool

	// brokerWriteMu serializes the check-then-act sections of every broker
	// write entry point (proposal submit and order place/modify). These are
	// seconds-long, low-frequency operations;
	// serialization is the correctness tool against double-submit TOCTOU
	// races, not a throughput concern. Cancel stays outside so a protective
	// cancel is never queued behind a longer placement flow.
	brokerWriteMu sync.Mutex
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
	// is cancelling or shrinking right now, under brokerWriteMu; it lets the
	// write gate accept the daemon-protective-guard origin for that order.
	protectiveStopGuardGrant atomic.Pointer[protectiveStopGuardWriteGrant]
	// protectiveStopGuardMu guards protectiveStopGuard, the guard's settle
	// clock and once-per-reason log memory.
	protectiveStopGuardMu sync.Mutex
	protectiveStopGuard   protectiveStopGuardState

	// reduceDedupeMu guards reduceDedupe, the short-TTL replay cache keyed by
	// a reduce submit's request_ref, so a double-tap or client retry replays
	// the recorded result and never sends a reduction or a basket twice.
	reduceDedupeMu sync.Mutex
	reduceDedupe   map[string]reduceDedupeEntry

	// minTickByConID caches broker-reported minimum price increments per
	// contract (see resolveContractMinTick).
	minTickMu      sync.Mutex
	minTickByConID map[int]float64

	// fxRates keeps last-known-good BASE-per-CCY exchange rates so one
	// failed FX snapshot quote cannot strip base-currency decoration from
	// a single positions/account response (see
	// repairCurrencyLedgerFXRatesCached in fx_cache.go).
	fxRates *fxRateCache
	// reconFX holds live quotes for the reconciliation sample; see recon_fx_quote.go.
	reconFX reconFXQuoteCache

	// accountSnapshots owns the short-lived, request-authored account summary
	// shared by Rulebook, Stress, brief, app, and CLI reads. Its zero value is
	// ready for use; connector session and broker scope are part of every key.
	accountSnapshots accountSnapshotAuthority
	cashLedger       cashLedgerAuthority
	// dailyPnLObservations keeps an observed same-session feed failure visible
	// after the close until a newer valid frame proves recovery.
	dailyPnLObservations dailyPnLObservationAuthority
	// setupMarkouts schedules and captures post-fill entry markouts for
	// Canary-placed preview-path fills; nil until daemon.db is bound.
	setupMarkouts *setupMarkoutRuntime
	// fillQuotes retains the quote at every fill Canary places or observes and
	// polls the account's executions; nil until daemon.db is bound.
	fillQuotes *fillQuoteRuntime
	// dailyPnLCloseCaptures pins each scope's account Daily P&L at the
	// official close, the only figure that may serve as the last completed
	// session's result.
	dailyPnLCloseCaptures dailyPnLCloseCaptureAuthority
	// accountIntraday records each session's net liquidation for display.
	accountIntraday accountIntradayAuthority
	// brokerPermissions keeps IBKR's trading permission per product class
	// as the broker's previews showed it (broker_permissions.go).
	brokerPermissions brokerPermissionStore
	// pushDeliveryProof retains the app host's latest Web Push delivery
	// proof; the daemon itself never sends a push.
	pushDeliveryProof pushDeliveryProofAuthority

	listener net.Listener

	mu               sync.Mutex
	endpoint         discover.Endpoint // post-discovery, fully concrete; mutated on reconnect (issue: AUTO rediscover)
	connector        *ibkrlib.Connector
	streams          map[string]context.CancelFunc
	lastConnectError string
	gatewayLog       logepisode.State
	gatewaySchedule  gatewaySchedule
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
	// initialAcceptLoopStartedForTest observes the exact startup boundary after
	// the RPC accept loop is exposed and before the initial connector goroutine
	// is launched. It lets the startup-order regression test assert that the
	// in-flight gate was already claimed at that boundary.
	initialAcceptLoopStartedForTest func()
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
	// serverCtx is captured at Start time so handlers can launch
	// reconnect goroutines whose lifetime tracks the daemon, not the
	// short-lived request ctx that triggered the rediscover.
	serverCtx    context.Context
	serverCancel context.CancelFunc

	// alertEvidenceMu runs evidence-bound alert commits one at a time
	// (withCheckedBrokerEvidence).
	alertEvidenceMu sync.Mutex
	// addContracts keeps option discovery's contract and chain lookups for
	// the trading day (add_contract_cache.go).
	addContracts addContractCache

	orderLifecycleHandlersMu sync.Mutex
	orderLifecycleHandlers   map[*ibkrlib.Connector]*orderLifecycleJournalBinding
	// orderEndpointLogged remembers, per order and socket, that the daemon
	// has said it manages an order through another socket than the one it
	// was placed through (logOrderEndpointDifference).
	orderEndpointLogged sync.Map
	// brokerOrderReportsForTest replaces the bound connector's order-ID
	// reports (validateReportedOwnOrder) in tests whose broker is faked
	// below the connector.
	brokerOrderReportsForTest *brokerOrderReports
	// orderLifecycleRegisterAfterCapture is a deterministic test seam for a
	// registration delayed across same-pointer Connector republication.
	orderLifecycleRegisterAfterCapture func()
	// orderLifecycleSessionCurrentForTest lets daemon tests isolate publication
	// identity from pkg/ibkr's intentionally opaque socket receipt.
	orderLifecycleSessionCurrentForTest func(*ibkrlib.Connector, ibkrlib.ConnectorSessionBinding) bool
	// marketHistorySessionCurrentForTest lets daemon tests end or continue
	// the broker session a remembered definition verdict is bound to.
	marketHistorySessionCurrentForTest func(broker.SessionBinding) bool
	// orderLifecyclePersistenceFailures advances whenever a broker lifecycle
	// callback could not be committed to daemon authority. While uncertain is
	// set, journal-derived Protection and Order Integrity negatives fail
	// closed. Only a complete, stable broker reconciliation may clear it.
	orderLifecyclePersistenceFailures  atomic.Uint64
	orderLifecyclePersistenceUncertain atomic.Bool

	// alertEvidenceArms tracks, per alert source, the last unavailable arm the
	// evidence heartbeat logged, so transitions log once rather than per tick.
	alertEvidenceArmMu sync.Mutex
	alertEvidenceArms  map[rpc.AlertSource]alertEvidenceArmState

	idleTimer   *time.Timer
	idleStop    chan struct{}
	activeConns int

	// subs owns refcounted market-data subscriptions shared between the
	// streaming quote handler, the snapshot quote handler, and any MCP
	// resource subscribers. Initialized in New (depends only on Server's
	// own pointer for the connector lookup).
	subs            *subManager
	displayMu       sync.Mutex
	displayStopping bool
	displayRuns     map[*displayRun]struct{}

	// expiryIVCache memoises per-(symbol, expiry) ATM IV so a fresh
	// chain read for SYM (chain.go) reuses results from earlier calls
	// within the TTL window. The first call pays the per-expiry
	// subscribe cost; subsequent calls are near-instant.
	expiryIVs *expiryIVCache

	// quoteLiquidity memoises 20-day average volume / dollar volume derived
	// from daily bars. Quote/watch can poll frequently, so this keeps the
	// hard liquidity gate cheap after the first snapshot.
	quoteLiquidity *quoteLiquidityCache
	// quoteHistory memoises the daily bars behind closed-market quote context
	// per contract until the market's next close.
	quoteHistory *quoteHistoryCache
	// marketDataWitnessAt is the last successful broker price observation.
	// It lets status distinguish a missing informational farm notice from a
	// failed quote path without treating the witness as durable entitlement.
	marketDataWitnessAt atomic.Int64

	// prevCloses memoises per-symbol previous-session close (tick 9)
	// so the positions handler can render daily-change deltas without
	// re-subscribing on every invocation. The first `canary positions`
	// call after daemon startup pre-warms; later calls are instant.
	prevCloses *prevCloseCache
	// optionStockQuotes keeps the last off-hours price the positions read
	// took for each option-only underlying (option_value_at_stock.go).
	optionStockQuotes optionStockQuoteCache

	// classifications memoises the broker's business classification of
	// held stock contracts for one connector session.
	classifications *classificationCache[ibkrlib.ConnectorSessionBinding]

	// greeks memoises per-option model-computation Greeks so the
	// positions handler doesn't re-subscribe to each option leg on
	// every invocation. Short TTL (60 s) because Greeks shift with
	// spot, but long enough to make back-to-back calls free.
	greeks *greeksCache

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
	// signal for the session (observed 2026-06-09, IBKR code 2157).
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
	// maintenanceWindows is the parsed broker reset schedule applied to
	// every connector this server constructs; see resolveMaintenanceWindows.
	maintenanceWindows []ibkrlib.MaintenanceWindow
	gatewayRestart     gatewayRestartMonitor
	// breadthConnectInFlight / breadthConnectFailStreak /
	// lastBreadthConnectAttemptAt mirror the primary lane's
	// connectInFlight / reconnectFailStreak / lastReconnectAttemptAt,
	// and exist for the same reason: the bulk lane is dialled from two
	// places that can both fire while an attempt is already running —
	// postConnectSetup on every primary (re)connect, and
	// breadthGatewayConnector on each of the ~503 fetches in a refresh
	// tick. A sync.Once used to stand in for this, which made the bulk
	// connector a once-per-PROCESS resource: the 2026-08-03 23:45 TWS
	// socket drop killed cid=16, the primary reconnected 26 s later,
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

	// contractStore persists symbol→conID resolutions across daemon
	// restarts. IBKR caps reqContractDetails at ~50 per 10 minutes
	// per ACCOUNT (the per-clientID isolation breadthConnector enables
	// doesn't help here — the cap is upstream); every restart that
	// re-resolves the 503 SPX members from scratch pays that bucket
	// over and over. The store loads at postConnectSetup and seeds
	// both connectors, saves every minute + on Stop. Reconstitution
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

	// rulesJournalMu serializes the legacy file-backed rule-transition seam;
	// daemon.db writes bypass it and commit transactionally in coreStore.
	rulesJournalMu sync.Mutex

	// coreStore is the daemon's sole live persistence authority. New resolves
	// its path but never opens it: only the Start winner may touch daemon.db,
	// after both the socket-specific instance lock and state-root persistence
	// lock have been acquired.
	macro            *macroCache
	macroLoopWG      sync.WaitGroup
	coreStore        *corestore.Store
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
	outsideOpeners     outsideOpenerWatch
	authorityCloseOnce sync.Once
	authorityCloseErr  error

	// cashSweepB is the cash sweep's read-only bond support: the bond
	// directory and TreasuryDirect's bill list (bond_directory.go).
	cashSweepB cashSweepBonds

	// orderJournal is the durable audit log for order intents and broker
	// lifecycle events. It is installed before order writes exist so status
	// and later handlers share one state primitive.
	orderJournal *orderJournalStore
	orderReads   orderReadCache
	// edgeProtection keeps the records the Edge protection link reads
	// (edge_protection_context.go).
	edgeProtection edgeProtectionJournal
	// strategyLineage is a read-through cache of durable submitted group
	// drafts. Position polling uses it to detect broken leg ratios without
	// rereading the complete order journal on every refresh.
	strategyLineageMu     sync.Mutex
	strategyLineageLoaded bool
	strategyLineage       map[string]rpc.StrategyOrderDraft
	// snapshotPoisonedFn replaces Connector.OpenOrderSnapshotPoisoned in
	// tests; openOrderSnapshotProtocolTimeout shortens a real poisoning's
	// 15 s protocol deadline for the connectors this daemon builds.
	snapshotPoisonedFn func(*ibkrlib.Connector) (time.Time, error, bool)
	// saleWaitsFn replaces saleWaitsOnOpenOrders in tests.
	saleWaitsFn func(time.Time) bool
	// portfolioHoldFn replaces Connector.PortfolioHold in tests.
	portfolioHoldFn func(*ibkrlib.Connector) (ibkrlib.PortfolioHold, bool)
	// backendLinkFn replaces Connector.BackendLink in tests of the same.
	backendLinkFn                    func(*ibkrlib.Connector) ibkrlib.BackendLinkReport
	openOrderSnapshotProtocolTimeout time.Duration
	// orderSnapshotFn is the open-order snapshot seam for the reconcile
	// sweep; nil resolves to the live connector's SnapshotOpenOrders.
	orderSnapshotFn func(context.Context) (ibkrlib.OpenOrderSnapshot, error)
	// cashPolicyCache keeps the cash settings facts' live inputs briefly;
	// cashPolicyBookForTest replaces them.
	cashPolicyCache       cashPolicyBookCache
	cashPolicyBookForTest func() cashPolicyBook
	// cashPolicyWriteFault, in tests, fails the protection file's write of a
	// two-file save after the constitution was written.
	cashPolicyWriteFault func(path string) error

	// openOrderInventoryForTest replaces brokerOpenOrderInventory whole in
	// hermetic tests that have no Connector; production leaves it nil.
	openOrderInventoryForTest func(ctx context.Context, fresh bool) (ibkrlib.OpenOrderSnapshot, brokerStateScope, error)
	// protectiveStopGuardPositionsForTest replaces the guard's portfolio
	// projection read in hermetic tests; production leaves it nil.
	protectiveStopGuardPositionsForTest func(ctx context.Context, scope brokerStateScope) ([]*ibkrlib.RawPosition, bool)
	// regimeSourcesForTest replaces the regime's public sources (FRED, the
	// Federal Reserve, Treasury, Cboe); nil reads the public sites.
	regimeSourcesForTest *regimeSources
	// simulator marks a daemon started for the TWS simulator (Options);
	// simulatorReconcile records its one reconcile event.
	simulator          bool
	simulatorShowcase  bool
	simulatorReconcile sync.Once
	// protectiveOCAConfirmWaitForTest shortens how long a sale waits for the
	// broker to confirm the change to Canary's own stop; zero keeps
	// protectiveOCAConfirmWait.
	protectiveOCAConfirmWaitForTest time.Duration
	// Test-only final-boundary seams. Production leaves these nil. They run
	// after evidence assembly and immediately before the stable commit/CAS.
	orderReconcileBeforeCommit     func()
	orderReconcileBeforeLatchClear func()
	protectionBeforeCommit         func()
	orderIntegrityBeforeCommit     func()
	stableBrokerEvidenceForTest    func(daemonBrokerEvidenceBinding, func() error) (bool, error)
	// protectionOrderSnapshot* retains only a short-lived, complete broker
	// inventory receipt for the 30-second Protection producer heartbeat. The
	// binding includes scope, connector epoch, and Connector order-lifecycle
	// generation; any later broker order event makes the receipt ineligible.
	protectionOrderSnapshotMu     sync.Mutex
	protectionOrderSnapshotCache  protectionOrderSnapshotCache
	protectionOrderSnapshotFlight *protectionOrderSnapshotFlight
	// orderReconcileLoopStarted gates the standing reconcile sweep to one
	// goroutine per Server lifetime across reconnect-driven
	// postConnectSetup re-runs.
	orderReconcileLoopStarted sync.Once
	// proposalOutcomes is the append-only measurement book for protection
	// proposals. It records submitted/fill/mark evidence keyed to proposal
	// identity and order-journal refs without storing raw preview tokens.
	proposalOutcomes *proposalOutcomeStore
	// platformSettings persists daemon-owned runtime preferences. Gateway,
	// account, trading mode, and build capability stay config/build owned;
	// this store only carries settings the operator may edit at runtime.
	platformSettings *platformSettingsStore
	// orderStaging owns the staging switch, the account staging is tied to
	// and the staged orders (order_staging.go).
	orderStaging        *orderStagingStore
	protectionPolicies  *protectionPolicyManager
	rulebookPolicies    *rulebookPolicyManager
	tradeProposals      *proposalEngine
	opportunityPolicies *opportunityPolicyManager
	opportunities       *opportunityEngine
	marketEvents        *marketEventCache
	// riskPolicies loads the operator's risk constitution
	// (risk-policy.toml); riskCapital owns the cash-flow-adjusted peak,
	// drawdown latch, capital events, overrides, and cadence records.
	// Advisory/shadow end to end in v1: neither may reach broker-write
	// authorization.
	riskPolicies *riskPolicyManager
	riskCapital  *riskCapitalStore
	// mandateHistory holds the decision-grade daily closes and
	// mandateVerdicts the kept mandate verdict (mandate_history.go,
	// mandate_verdict.go).
	mandateHistory  mandateHistoryStore
	mandateVerdicts mandateVerdictCache
	// regimeGate keeps the last measured regime gate (regime_gate.go).
	regimeGate regimeGateCache
	// coreTargets keeps every registered strategy's frozen monthly decisions
	// and contract pins (strategy_target.go, core_resolve.go).
	coreTargets coreTargetStore
	// liveMarkFillsForTest replaces the journals' own fills a live entry's
	// kill mark is written with (strategy_kill_live.go). Tests only.
	liveMarkFillsForTest func() strategyFills
	// coreListingsForTest replaces the broker's listing lookup behind
	// core.resolve and the core's contract pin.
	coreListingsForTest func(context.Context, ibkrlib.ListingRequest) ([]ibkrlib.Listing, *ibkrlib.BondLookupTrace, error)
	// mandateHistoryFetchForTest replaces the broker history read and
	// mandatePositionsForTest the positions read behind the mandate.
	mandateHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)
	// mandateBreachForTest replaces the proposals snapshot as the source of
	// the mandate reduction's state and open episode (mandate_episode.go).
	mandateBreachForTest    func() (state, episode string)
	mandatePositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// marketHistoryFetchForTest replaces the broker read behind the shared
	// bounded history request (market_cache.go). Tests only.
	marketHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)
	// marketReadLookForTest replaces every quote look of market.read: an
	// index or share line, or a futures root, for which it also names the
	// dated contract.
	marketReadLookForTest func(context.Context, rpc.ContractParams) (broker.BriefQuote, string, error)
	// marketReadPositionsForTest replaces the positions read behind
	// market.read's held block. Tests only.
	marketReadPositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// replayHistoryFetchForTest replaces the broker history read behind the
	// Edge replay (replay_history.go) and stands in for an online gateway.
	replayHistoryFetchForTest func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error)
	// replayFetches holds the replay's broker history reads in flight.
	replayFetches replayFetchStore
	// levelFill holds the level replay's background read of five-minute
	// bars in flight.
	levelFill levelFillStore
	// orderLimitsNLV is the latest current account reading the order cap
	// in force scales with ([order_limits], order_limits.go).
	orderLimitsNLV orderLimitsNLVState
	// nudges owns only opaque governance occurrence state. Eligibility remains
	// a pure projection over risk/recon/capital/pin authorities.
	nudges *nudgeStateStore
	// Test-only deterministic seams. Production leaves all nil.
	nudgeScanCheckpoint   func(string)
	shadowBookkeepingHook func()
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
	mandateEpisode mandateEpisodeClock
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
	// Test-only seams for the broker fetch and retained-statement projection.
	// Production leaves both nil and uses the concrete implementations.
	flexFetchOnceFn          func(context.Context, time.Time) (flexFetchOutcome, error)
	flexProjectionFn         func(context.Context) error
	flexRawDateRangeLockedFn func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error)
	flexRetainRawFn          func([]byte) (flexFetchOutcome, error)
	// edgeWake drives the single-worker, read-only Edge rebuild queue. Reads
	// never write this channel; only startup, new statement evidence, and a
	// successful gateway connection may schedule background work.
	edgeWake        chan struct{}
	edgeWorkerWG    sync.WaitGroup
	edgeBusy        atomic.Bool
	edgeHealth      edgePublicationHealthCache
	edgeFetchBarsFn func(context.Context, ibkrlib.Contract, int) ([]ibkrlib.HistoricalBar, error)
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
	edgeFetchMarketBarsFn  func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error)
	edgeFlexFetchRangeFn   func(context.Context, time.Time, time.Time) (flexFetchOutcome, error)
	edgeScheduleRebuildFn  func(time.Duration)
	// scorecardWake drives the single-worker decision scorecard pass
	// (internal-docs/design/decision-scorecard.md): the ledger append, the
	// bounded history fetch and the evaluation the read serves.
	scorecardWake     chan struct{}
	scorecardWorkerWG sync.WaitGroup
	scorecardBusy     atomic.Bool
	// earnings backs the trading rulebook's catalyst rules (6-8); LKG cache,
	// async refresh only — never fetched on a snapshot or preview path.
	earnings *earningsCache
	// earningsTerminal is exact-contract, provenance-bound terminal issuer
	// evidence loaded from daemon.db. An optional operator file can update the
	// SQLite authority at startup; symbol text alone never grants an exemption.
	earningsTerminal *earningsTerminalStore
	// reviewedTerminalHeld is the last held-stock set that matched reviewed
	// terminal evidence exactly, carried to each new connector so it never
	// probes those stocks after a reconnect. See reviewed_terminal_holdings.go.
	reviewedTerminalMu    sync.Mutex
	reviewedTerminalHeld  map[string]ibkrlib.ReviewedTerminalStock
	reviewedTerminalKnown bool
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
	// ensurePolicyFiles runs the policy-file ensure step at Start.
	ensurePolicyFiles bool
	// shutdownStarted is Options.ShutdownStarted.
	shutdownStarted func()
	// connectorEpoch changes whenever the daemon publishes or removes the
	// primary connector. Rulebook cache/journal bindings use it to invalidate
	// evidence across reconnects even when account/mode text is unchanged.
	connectorEpoch uint64
	// brokerAdapter is the read seam over connector (internal/broker), one
	// per connector, built on first use by brokerReads and replaced when the
	// connector is; brokerGeneration counts the adapters built, so a binding
	// of an earlier adapter is never current on a later one.
	brokerAdapter    *brokerIBKR.Adapter
	brokerGeneration uint64
	// rulesRegimeStage latches the bucketed regime lifecycle stage for the
	// rulebook's regime-conditional thresholds, persisted across restarts
	// (rules-regime-stage.json) so a bounce mid-stress cannot reset
	// thresholds to calm. The kick fields single-flight the async refresh.
	rulesRegimeStageMu     sync.Mutex
	rulesRegimeStage       rulesRegimeStageState
	rulesRegimeStageLoaded bool
	rulesRegimeKickAt      time.Time
	rulesRegimeKickBusy    atomic.Bool
	proposalsStarted       sync.Once
	opportunitiesStarted   sync.Once
	// orderTokens signs preview tokens. Tokens are local intent artifacts;
	// they are not broker orders and cannot submit anything until a separate
	// gated place handler exists.
	orderTokens *orderTokenSigner
	// decisions appends proposal preview, prepare and submit decisions to
	// events.jsonl beside daemon.db; nil records nothing.
	decisions *decisionLog
	// previewSessionAt replaces the official calendar behind the preview
	// session gate and proposal readiness; nil reads marketcal.
	previewSessionAt func(marketcal.Market, time.Time) (marketcal.Session, error)
	// orderStockPhaseAt replaces the US stock trade-day phase behind the
	// outside-hours order rule (outsideHoursRefusal); tests only.
	orderStockPhaseAt func(time.Time) (marketcal.Phase, bool)
	// answerPath remembers, per connection lane, when a history stall was
	// last redialled.
	answerPath answerPathSupervisor
	// orderPreview* hooks let tests exercise the full preview gate/token path
	// without a live gateway. Nil hooks use the production connector-backed
	// implementations.
	orderPreviewQuote func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error)
	// orderPreviewSidesQuoteForTest replaces the bid/ask quote a draft priced
	// from both sides reads (fetchPreviewSidesQuote); nil uses orderPreviewQuote.
	orderPreviewSidesQuoteForTest func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error)
	// orderPreviewExactQuoteForTest replaces the exact-session read under a
	// broker authority, with whether it waits for both sides.
	orderPreviewExactQuoteForTest func(context.Context, rpc.ContractParams, time.Duration, bool) (rpc.OrderQuoteSnapshot, error)
	orderPreviewPositionImpact    func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error)
	orderRiskAuthorityForTest     func(context.Context, rpc.TradingStatus, rpc.ContractParams, string, int) (orderPositionAuthority, error)
	orderFXRateForTest            func(context.Context, string, string, time.Duration) (float64, time.Time, error)
	reconFXQuoteForTest           reconFXFetch
	orderContractResolverForTest  func(context.Context, rpc.ContractParams, time.Duration) (rpc.ContractParams, error)
	// addSearchForTest answers the broker's listing search.
	addSearchForTest        func(context.Context, string) ([]broker.Listing, error)
	orderBondDetailsForTest func(context.Context, int, string) ([]ibkrlib.BondContractDetails, error)
	// orderBondLookupForTest replaces the preview's bond lookup by identifier.
	orderBondLookupForTest func(context.Context, ibkrlib.BondContractRequest) ([]ibkrlib.BondContractDetails, error)
	// orderDeltaPositionsForTest replaces the positions read the
	// delta-reducing exit exemption measures its underlying from.
	orderDeltaPositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// Synthetic exact-position receipts and lifecycle frontiers for fill-lag tests.
	reduceFillSnapshotForTest   func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error)
	reduceFillGenerationForTest func() uint64

	// reducePositionsForTest replaces the positions read behind a reduce
	// preview, sweep and tokened submit (reducePositions).
	reducePositionsForTest func(context.Context) (*rpc.PositionsResult, error)
	// heldOptionRowsForTest replaces the option rows an exit plan reads its
	// line from (heldOptionRows).
	heldOptionRowsForTest func(symbol string) ([]rpc.PositionView, error)
	// optionUnderlyingCloseForTest replaces the quote read behind an
	// option-only underlying's close (prewarmOptionUnderlyingCloses).
	optionUnderlyingCloseForTest func(context.Context, rpc.ContractParams) (float64, bool)
	// reduceHedgeFutureForTest replaces the hedge plan's read of the front
	// Micro S&P future and its quote (reduceHedgeFuture).
	reduceHedgeFutureForTest func(context.Context) (rpc.ContractParams, *rpc.Quote, error)
	// reduceLegQuoteForTest replaces the exact-contract quote a reduce plan
	// reads for a leg whose position row has no two-sided quote
	// (reduceLegQuote).
	reduceLegQuoteForTest    func(context.Context, rpc.ContractParams) (*rpc.Quote, error)
	orderPreviewWhatIf       func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error)
	orderWritesEnabled       func() bool
	gatewayReadyForTrading   func() bool
	gatewayAccountForTrading func() string
	orderReserveBrokerID     func(context.Context) (int, error)
	orderPlaceBroker         func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error
	// orderStageBroker replaces the stage-only sender in tests.
	orderStageBroker     func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error
	orderCancelBroker    func(context.Context, int) error
	optionExerciseBroker func(context.Context, ibkrlib.OptionExerciseRequest) error
	// twsOrderControlRun replaces the client-0 control connection in tests;
	// nil runs ibkrlib.RunTWSOrderControl against the configured endpoint.
	twsOrderControlRun func(context.Context, ibkrlib.TWSOrderControlConfig, string, ibkrlib.TWSOrderControlTarget, ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error)
	// orderWriteBindingForTest and orderWriteBeforeBrokerSend are deterministic
	// transaction-boundary seams for trading-tag tests. Production leaves both
	// nil; broker writes then require a real ready Connector session.
	orderWriteBindingForTest        func(rpc.TradingStatus) (*ibkrlib.Connector, uint64, ibkrlib.ConnectorSessionBinding, brokerStateScope)
	orderWriteBeforeBrokerSend      func()
	orderWriteOriginBlockersForTest func(rpc.TradingStatus, string) []rpc.TradingBlocker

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
	// stressEvaluationSourceReaderForTest exercises the real evaluator against
	// typed source receipts without constructing a broker wire session.
	stressEvaluationSourceReaderForTest stressEvaluationSourceReader
	rulebookRefreshLoopWG               sync.WaitGroup
	regimeConsumerWakeMu                sync.Mutex
	regimeConsumerRevision              int64
	// Successful canonical gamma publications invalidate only Regime's refresh
	// schedule and signal this capacity-one daemon-owned wake. The prior Regime
	// authority remains visible until a complete replacement publishes.
	regimeRefreshWake chan struct{}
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
	dataHealthObserveTest    func(context.Context, alertShadowDataHealthInput) error
	dataHealthObserveBackoff time.Duration
	alertShadowLoopWG        sync.WaitGroup
	retentionLoopWG          sync.WaitGroup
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

	lock *instanceLock

	// configIssues are the parts of config.toml that could not be read and
	// run on Canary's defaults; configIssuesAt is when they were read.
	configIssuesMu sync.Mutex
	configIssues   []config.Issue
	configIssuesAt time.Time

	logger *Logger

	// attempterFactory builds a connectAttempter for a candidate endpoint
	// during the failover loop. Production uses buildAttempter (which
	// wraps newConnector). Tests override this to inject a fake that
	// decides per-port whether the handshake "succeeds." Set by New;
	// callers that construct *Server directly (legacy tests) get a nil
	// factory and must either assign it themselves or only exercise
	// code paths that don't connect.
	attempterFactory func(discover.Endpoint) connectAttempter
}

// Options configures a Server.
type Options struct {
	Config     *config.Resolved
	SocketPath string
	Version    string
	Logger     *Logger
	// StateDatabasePath overrides daemon.db for isolated tests and offline
	// verification. Production leaves it empty and uses the XDG state root.
	StateDatabasePath string
	// DisableMacroSources keeps offline embeddings and hermetic CLI test binaries
	// from starting public network readers, while retained records remain readable.
	DisableMacroSources bool
	// ConfigIssues names the parts of config.toml the daemon could not read;
	// each runs on Canary's default and is reported, never fatal.
	ConfigIssues []config.Issue
	// EnsurePolicyFiles writes missing policy files from Canary's templates and
	// migrates existing ones in place once the instance lock is held (owner
	// decision 2026-09-26). Only the real daemon entry point sets it, so a test
	// server never touches a home directory.
	EnsurePolicyFiles bool
	// ShutdownStarted is called once the serving loop has ended, before any
	// teardown step runs. The daemon entry point bounds the teardown from
	// there: on 2026-11-17 a teardown step waited without end on a lock the
	// connection held, the process kept its pid and instance lock with no
	// socket, and canary restart could not take over.
	ShutdownStarted func()
	// Simulator runs the daemon against the TWS simulator (pkg/ibkr/twssim)
	// for cmd/canary-sim and hermetic end-to-end tests; the installed binary
	// never sets it. Start refuses it unless the config pins a loopback,
	// non-IBKR port, a DU account and paper mode; simulation.go says what it
	// changes.
	Simulator bool
}

// envSimPreset names the simulator preset cmd/canary-sim runs. The daemon
// reads it only under Options.Simulator, where "showcase" enables non-flat
// synthetic regime curves for the demo. It is an environment value and not an
// Options field because canary-sim must also compile against the previous
// release's daemon: the store-compatibility gate lays this tree's canary-sim
// over that release, and a field it lacks stops the build (2026-12-17).
const envSimPreset = "CANARY_SIM_PRESET"

// New constructs a Server with the supplied options.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = NewLogger(os.Stderr, opts.Config.Daemon.LogLevel)
	}
	s := &Server{
		configIssues:        append([]config.Issue(nil), opts.ConfigIssues...),
		configIssuesAt:      time.Now().UTC(),
		ensurePolicyFiles:   opts.EnsurePolicyFiles,
		shutdownStarted:     opts.ShutdownStarted,
		disableMacroSources: opts.DisableMacroSources || opts.Simulator,
		simulator:           opts.Simulator,
		simulatorShowcase:   opts.Simulator && strings.TrimSpace(os.Getenv(envSimPreset)) == "showcase",
		cfg:                 disableIBKRHosts(opts.Config),
		opend:               newOpenDBroker(opts.Config, opts.Version),
		socketPath:          opts.SocketPath,
		version:             opts.Version,
		now:                 time.Now,
		streams:             map[string]context.CancelFunc{},
		idleStop:            make(chan struct{}),
		logger:              opts.Logger,
		expiryIVs:           newExpiryIVCache(),
		quoteLiquidity:      newQuoteLiquidityCache(),
		quoteHistory:        newQuoteHistoryCache(),
		prevCloses:          newPrevCloseCache(),
		classifications:     newClassificationCache[ibkrlib.ConnectorSessionBinding](),
		greeks:              newGreeksCache(),
		zeroGamma:           newGammaZeroCache(),
		fxRates:             newFXRateCache(),
	}
	if opts.StateDatabasePath != "" {
		s.coreStorePath = opts.StateDatabasePath
	} else {
		s.coreStorePath, s.coreStorePathErr = defaultDaemonDatabasePath()
		s.productionStateDatabase = true
	}
	if s.coreStorePathErr == nil {
		s.decisions = newDecisionLog(s.coreStorePath)
	}
	if s.opend != nil {
		s.opend.SetLineBudget(s.opendBudget.allowed)
	}
	s.attempterFactory = s.buildAttempter
	s.installSubs()
	s.installBreadthEngine()
	s.installMembersRefresher()
	s.installContractStore()
	s.installStreakStore()
	s.installStressDecisionJournal()
	s.installOrderJournalStore()
	s.installProposalOutcomeStore()
	s.installPlatformSettingsStore()
	s.installProtectionPolicyManager()
	s.installRulebookPolicyManager()
	s.installRiskPolicyManager()
	s.installRiskCapitalStore()
	s.installNudgeStateStore()
	s.installProposalEngine()
	s.installOpportunityPolicyManager()
	s.installOpportunityEngine()
	s.installMarketEventCache()
	s.installRegimeSeriesCache()
	s.installRegimeHistoryCache()
	s.installGammaZeroCache()
	s.installFXRateCache()
	s.installEarningsCache()
	s.installEarningsTerminalStore()
	if s.zeroGamma != nil {
		s.zeroGamma.setPublicationCallback(s.handleGammaPublication)
	}
	return s
}

// installFXRateCache installs the legacy codec path without reading it.
// Server.New runs before the persistence lock; only the unpublished cutover
// importer may read legacy JSON. Start later attaches daemon.db and loads its
// current FX projection.
func (s *Server) installFXRateCache() {
	dir, err := fxRateStoreDefaultDir()
	if err != nil {
		s.logger.Warnf("fx rate cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.fxRates = newFXRateCacheWithStoreCold(newFXRateStore(dir), time.Now, s.logger)
}

// installEarningsCache installs the legacy codec path cold for the same
// pre-lock reason as installFXRateCache. Start replaces it with daemon.db.
func (s *Server) installEarningsCache() {
	dir, err := fxRateStoreDefaultDir()
	if err != nil {
		s.logger.Warnf("earnings cache: resolve dir: %v (persistence disabled)", err)
		dir = ""
	}
	cache := newEarningsCacheCold(dir, s.logger.Warnf, s.logger.Debugf)
	// The WSH feed comes through the IBKR connector; under OpenD each held name
	// would warn of a gateway outage on every read.
	if s.opend == nil {
		if err := cache.setSecondaryProvider(earningsWSHProvider, s.fetchWSHEarningsProvider); err != nil {
			s.logger.Warnf("earnings cache: install IBKR WSH provider: %v", err)
		}
		cache.setSecondaryEntitlementProbe(s.probeWSHEntitlement)
	}
	if err := cache.setIdentityFetcher(s.fetchEarningsIdentity); err != nil {
		s.logger.Warnf("earnings cache: install broker identity reader: %v", err)
	}
	if s.simulator {
		// A simulated daemon asks no public earnings site; the loopback
		// discard port refuses at once.
		cache.fetchURL = simulatorOfflineURL + "/%s"
	}
	s.earnings = cache
}

func (s *Server) installEarningsTerminalStore() {
	path := ""
	if s.cfg != nil {
		path = s.cfg.Rulebook.TerminalEvidenceFile
	}
	s.earningsTerminal = newEarningsTerminalStore(path)
}

// installGammaZeroCache replaces the bootstrap in-memory gamma cache
// with a store-backed one. Best-effort: a missing XDG_CACHE_HOME /
// HOME pair leaves the in-memory cache in place — every restart pays
// the full multi-minute compute, but the daemon itself starts fine.
//
// When the store is attached, the cache's first use loads any persisted
// result from today's NY session as the current one, so the first caller after
// restart skips the compute; failing that, the latest compatible prior
// result is served as last-good context. See
// docs/docs/internals/gamma-cache.md for the cost/benefit
// rationale (cold combined runs can cross the 5-min threshold).
func (s *Server) installGammaZeroCache() {
	dir, err := gammaZeroStoreDefaultDir()
	if err != nil {
		s.logger.Warnf("gamma cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.zeroGamma = newGammaZeroCacheWithStore(newGammaZeroStore(dir), time.Now(), gammaServerLog{s})
	if diagPath, diagErr := gammaSkewDiagDefaultPath(); diagErr == nil {
		s.zeroGamma.skewDiag = &gammaSkewDiagJournal{path: diagPath}
	} else {
		s.logger.Warnf("gamma skew diag: resolve path: %v (journaling disabled)", diagErr)
	}
	s.gammaOI = newGammaOpenInterestStore(dir)
	s.gammaGrids = newExpiryGridStore(dir)
}

// installStreakStore constructs the regime-streak persistence layer.
// Best-effort: a missing XDG_CACHE_HOME / HOME pair leaves streaks
// nil and the daemon runs without persistence (every restart resets
// the counters). The regime-snapshot path nil-guards before calling
// Tick so the rest of the row population continues unaffected.
func (s *Server) installStreakStore() {
	dir, err := DefaultStreakStoreDir()
	if err != nil {
		s.logger.Warnf("regime streaks: resolve cache dir: %v (counters disabled)", err)
		return
	}
	s.streaks = NewStreakStore(dir)
	if path, err := regimeDecisionsDefaultPath(); err != nil {
		s.logger.Warnf("regime decisions: resolve state path: %v (journal disabled)", err)
	} else {
		s.regimeDecisions = &regimeDecisionJournal{path: path}
	}
}

func (s *Server) installOrderJournalStore() {
	path, err := defaultOrderJournalPath()
	if err != nil {
		s.warnf("order journal: resolve state path: %v (order audit disabled)", err)
		return
	}
	s.orderJournal = newOrderJournalStore(path)
}

func (s *Server) installPlatformSettingsStore() {
	path, err := defaultPlatformSettingsPath()
	if err != nil {
		s.warnf("platform settings: resolve state path: %v (runtime settings disabled)", err)
		return
	}
	// New runs before the instance/persistence locks are won. Resolve the
	// legacy path for the explicit cutover only; never read it here. The Start
	// winner imports it into an unpublished daemon.db, then bindCore publishes
	// the authoritative value.
	s.platformSettings = &platformSettingsStore{path: path, data: platformSettingsData{Version: platformSettingsDocVersion}}
}

func (s *Server) installRegimeSeriesCache() {
	dir, err := regimeSeriesCacheDefaultDir()
	if err != nil {
		s.logger.Warnf("regime series cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.regimeSeries = newRegimeSeriesCache(dir, s.warnf)
}

func (s *Server) installRegimeHistoryCache() {
	dir, err := regimeHistoryCacheDefaultDir()
	if err != nil {
		s.logger.Warnf("regime history cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.regimeHistory = newRegimeHistoryCache(dir, s.warnf)
	s.regimeHistory.opend = s.opend != nil
}

// infof / warnf are nil-safe wrappers around s.logger. The tests that
// construct a zero-value Server directly (breadth_connector_test.go)
// reach installBreadthEngine / installMembersRefresher with logger=nil;
// these wrappers let those tests keep working without seeding a logger
// the test doesn't need.
func (s *Server) infof(format string, args ...any) {
	if s.logger != nil {
		s.logger.Infof(format, args...)
	}
}

func (s *Server) warnf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warnf(format, args...)
	}
}

func (s *Server) debugf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Debugf(format, args...)
	}
}

// installContractStore constructs the legacy contract-cache codec used to
// locate cutover input. Runtime attachment switches it to daemon.db before any
// load; if legacy path resolution fails, attachCoreMarketAuthority installs a
// cold codec directly against SQLite.
func (s *Server) installContractStore() {
	dir, err := ibkrlib.DefaultContractStoreDir()
	if err != nil {
		s.logger.Warnf("contract cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.contractStore = ibkrlib.NewContractStore(dir)
}

// installBreadthEngine builds the SPX 50-DMA breadth engine and
// attaches it to s. Construction is best-effort: a failure to resolve
// the on-disk cache dir is logged but does not block daemon startup —
// the engine field stays nil and handleBreadthSPX answers with
// ErrIBKRUnavailable, the gateway-unavailable error.
//
// The fetcher closes over s.breadthGatewayConnector — the dedicated
// bulk-historical client — so breadth's ~500-name fan-out runs against
// its own IBKR clientID, separate from the primary connector that
// serves interactive RPCs and the gamma compute. Reading the live
// pointer on every call lets the engine survive a bulk-connector
// reconnect without re-instantiation, mirroring the primary-thunk
// pattern.
//
// Members seeding: resolveBreadthMembers, deferred via
// spx.Options.MembersFn to the engine's first actual members use —
// not read at construction. daemon.New runs before Server.Start
// acquires the single-instance flock, so every autospawn race loser
// builds a full Server; an eager read here made each loser re-read
// the members cache and append its own "loaded N members from cache"
// INFO line to the shared daemon log (2026-06-09: ~10 interleaved
// lines per spawn burst, same mechanism as the gamma persisted-cache
// fix). The winning daemon logs the source exactly once, on first
// breadth use, so a human triaging breadth values can still confirm
// which list is in play.
func (s *Server) installBreadthEngine() {
	dir, err := spx.DefaultDir()
	if err != nil {
		s.logger.Warnf("breadth: resolve cache dir: %v (engine disabled)", err)
		return
	}
	fetcher := newBreadthFetcher(s.breadthGatewayConnector)
	s.breadth = spx.New(spx.NewStore(dir), fetcher, spx.Options{
		Logger: s.logger, MembersFn: s.resolveBreadthMembers, DeferStoreLoad: true,
		HealthGate: s.breadthLaneHealth, ConnectionOutage: s.breadthConnectionOutage,
	})
}

// breadthConnectionOutage takes the breadth engine's connection failures, the
// ones typed ErrIBKRUnavailable, to their owner: the bulk lane's connect path.
// Whatever saw the lane down (the health gate, the fetcher's connector read)
// asked for a redial (triggerBreadthConnect); a failed dial reports itself
// through breadthConnectWarnf, which joins the gateway's incident while the
// primary session is not ready and is otherwise the lane's own episode, and a
// dial that succeeds kicks the scheduler with nothing to report. The engine's
// lines for the same outage were duplicates: on 2026-10-07 "bulk connector is
// not ready" and "historical session changed during read" warned at 23:47:00,
// two minutes after TWS's 23:45 restart.
func (s *Server) breadthConnectionOutage(err error) bool {
	if !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
		return false
	}
	s.debugf("breadth: %v", err)
	return true
}

// breadthLaneHealth is the engine's transport gate: nil when a fan-out is
// worth attempting, an error naming why not. It reads the bulk lane's OWN
// connector state — the lane has its own cid and its own farm notices — so a
// primary that looks healthy cannot green-light a sweep on a dead second
// lane. Called once per planned symbol during a sweep; everything here is an
// in-memory read.
func (s *Server) breadthLaneHealth() error {
	s.mu.Lock()
	c := s.breadthConnector
	s.mu.Unlock()
	if c == nil || !c.IsReady() {
		s.triggerBreadthConnect()
		return fmt.Errorf("%w: breadth bulk connector is not ready", ibkrlib.ErrIBKRUnavailable)
	}
	if farm, impaired := breadthLaneFarmImpaired(c); impaired {
		return breadthFarmGateError(farm)
	}
	return nil
}

func breadthFarmGateError(farm ibkrlib.DataFarmStatus) error {
	err := fmt.Errorf("data farm %s is %s; fan-out deferred", farm.Name, farm.Status)
	if strings.EqualFold(strings.TrimSpace(farm.Type), "historical") {
		return &spx.RecoveryGateError{Cause: err}
	}
	return err
}

// breadthLaneFarmImpaired reports an explicit broken/disconnected notice on
// the lane's historical or connectivity farm rows. Absence of any notice is
// NOT impairment — a gateway that never replayed its farm burst must not
// starve breadth — and "inactive" is routine off-hours idling.
func breadthLaneFarmImpaired(c *ibkrlib.Connector) (ibkrlib.DataFarmStatus, bool) {
	if c == nil {
		return ibkrlib.DataFarmStatus{}, false
	}
	for _, farm := range c.DataFarmStatuses() {
		farmType := strings.ToLower(strings.TrimSpace(farm.Type))
		if farmType != "historical" && farmType != "connectivity" {
			continue
		}
		if dataFarmNeedsAttention(farm.Status) {
			return farm, true
		}
	}
	return ibkrlib.DataFarmStatus{}, false
}

// resolveBreadthMembers is the deferred members source for the breadth
// engine (see installBreadthEngine for why it must not run at
// construction). Prefers the runtime-refreshed daemon.db membership
// projection over the embedded list, so a daemon installed from a months-old
// release that has since persisted a fresher list serves current membership
// immediately. Falls back to the embedded list when no valid projection is
// available. Logs the chosen source — the engine's sync.Once gate
// guarantees at most one line per process lifetime.
func (s *Server) resolveBreadthMembers() []string {
	if path, perr := spx.MembersDefaultPath(); perr == nil {
		if loaded, asOf, ok := spx.LoadExternal(path); ok {
			s.infof("breadth: loaded %d members from cache (as_of %s)", len(loaded), asOf.Format("2006-01-02"))
			return loaded
		}
	}
	embedded, asOf := spx.MemberList()
	s.infof("breadth: using embedded members list (%d names, as_of %s)", len(embedded), asOf.Format("2006-01-02"))
	return embedded
}

// installMembersRefresher stands up the runtime SPX-members refresher.
// The refresher fetches Wikipedia's constituent list daily at 02:30 ET plus on
// startup catch-up, commits current state and an observation to daemon.db, and
// pushes new lists into the breadth engine.
//
// Construction is best-effort:
//   - breadth engine missing (cache-dir failure) → no refresher.
//   - members cache path unresolvable (HOME unset) → no refresher.
//
// The CANARY_SPX_MEMBERS_AUTO_REFRESH env var (symmetric override:
// "1" force-on, "0" force-off, unset defers) takes precedence over the
// TOML [spx] members_auto_refresh field. The status renderer surfaces
// which gate is active. Run() is launched separately in
// postConnectSetup so the refresher's goroutine lifetime tracks
// serverCtx.
func (s *Server) installMembersRefresher() {
	if s.breadth == nil || s.simulator {
		return // a simulated daemon reads the embedded members list only
	}
	cachePath, err := spx.MembersDefaultPath()
	if err != nil {
		s.warnf("members refresh: resolve cache path: %v (refresher disabled)", err)
		return
	}

	// Resolve env+config to a single enabled/disabled decision plus
	// the reason. Env wins when present; otherwise TOML governs. The
	// reason flags drive the status row's `disabled (env)` /
	// `disabled (config)` suffix so a confused user knows which knob
	// to flip.
	envEnabled, envForced := config.SPXMembersAutoRefreshFromEnv()
	configEnabled := s.cfg.SPX.MembersAutoRefreshEnabled()

	var enabled, pinnedByEnv, pinnedByConfig bool
	switch {
	case envForced:
		enabled = envEnabled
		pinnedByEnv = !envEnabled
	default:
		enabled = configEnabled
		pinnedByConfig = !configEnabled
	}
	_ = enabled // refresher derives state from the Pinned* flags

	fetch := func(ctx context.Context) ([]string, time.Time, error) {
		symbols, sectors, asOf, err := spx.FetchAndParseWithSectors(ctx, spx.WikipediaURL)
		if err == nil && len(symbols) >= spx.MinMembers && len(symbols) <= spx.MaxMembers {
			// The sector map rides along with a membership page that passed
			// the same sanity band; the refresher keeps deciding about members.
			// An accepted map is kept in daemon.db so a restart resumes from it.
			if spx.SetSectors(sectors, asOf) {
				if err := spx.SaveSectors(cachePath, sectors, asOf); err != nil {
					s.warnf("members refresh: persist sector map: %v", err)
				}
			}
		}
		return symbols, asOf, err
	}
	s.membersRefresher = spx.NewRefresher(spx.RefresherOptions{
		Engine:         s.breadth,
		CachePath:      cachePath,
		Fetch:          fetch,
		Logger:         s.logger,
		PinnedByConfig: pinnedByConfig,
		PinnedByEnv:    pinnedByEnv,
	})
	s.membersCachePath = cachePath
}

// breadthGatewayConnector returns the bulk-historical IBKR connector
// dedicated to the breadth refresh, or nil if it hasn't completed
// its handshake yet. Snapshot under s.mu mirrors gatewayConnector's
// read pattern so handlers reading the pointer never see it mid-Stop.
//
// Like gatewayConnector, a nil/dead result kicks off a rebuild in the
// background and returns nil for THIS call: the caller is one leg of a
// fan-out that has 502 siblings and a 12-minute retry cadence behind
// it, so blocking here to wait out a handshake would buy nothing.
// triggerBreadthConnect throttles itself, so the remaining legs of the
// same tick cost a mutex each.
//
// This deliberately does not fall through to the primary connector.
// Breadth's whole reason for a second clientID is to keep a 503-name
// historical sweep off the lane that serves interactive RPCs; failing
// the tick is the correct outcome when the bulk lane is down.
func (s *Server) breadthGatewayConnector() *ibkrlib.Connector {
	if s.opend != nil {
		return nil
	}
	s.mu.Lock()
	c := s.breadthConnector
	s.mu.Unlock()
	if c == nil || !c.IsReady() {
		s.triggerBreadthConnect()
		return nil
	}
	return c
}

// claimBreadthConnect reserves the bulk lane's single dial slot,
// returning true iff the caller now owns it and must run
// breadthConnectFlow (which releases it). Mirrors the gate inside
// triggerReconnect, including the ordering: the cheap refusals come
// first so a zero-value Server — the shape used by unit tests and by
// autospawn race losers that never reach Start — returns before
// touching s.now.
func (s *Server) claimBreadthConnect() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.breadthConnectInFlight {
		return false
	}
	// IsReady, not a nil check: a connector whose socket died still
	// holds a non-nil pointer, and that state is exactly the one that
	// stranded breadth for 7 h.
	if s.breadthConnector != nil && s.breadthConnector.IsReady() {
		return false
	}
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		return false
	}
	now := s.now()
	if s.breadthConnectFailStreak > 0 &&
		now.Sub(s.lastBreadthConnectAttemptAt) < s.gatewayApp.quietPeriod(s.breadthConnectFailStreak) {
		return false
	}
	s.breadthConnectInFlight = true
	s.lastBreadthConnectAttemptAt = now
	return true
}

// breadthLaneDown reports whether the bulk lane is known dead, plus the
// failure streak and the last dial attempt so a status row can describe it
// without inventing a timestamp.
//
// The zero lastBreadthConnectAttemptAt is the gate that keeps daemon
// start-up out of the "down" state: before postConnectSetup has dialled the
// bulk lane once, a nil connector is the expected shape, not a fault. After
// that first attempt a non-ready connector is exactly the state that
// stranded breadth for 7 h, and saying so is the point.
func (s *Server) breadthLaneDown() (down bool, failStreak int, lastAttempt time.Time) {
	s.mu.Lock()
	c := s.breadthConnector
	failStreak = s.breadthConnectFailStreak
	lastAttempt = s.lastBreadthConnectAttemptAt
	s.mu.Unlock()
	if lastAttempt.IsZero() {
		return false, failStreak, lastAttempt
	}
	return c == nil || !c.IsReady(), failStreak, lastAttempt
}

// releaseBreadthConnect hands the dial slot back and folds the outcome
// into the backoff streak. Success resets it so the next genuine drop
// reconnects immediately; failure widens the quiet period
// (gatewayAppWatch.quietPeriod: 1s→15s, a minute while no IBKR app runs),
// the same gate the primary lane uses.
func (s *Server) releaseBreadthConnect(ok bool) {
	s.mu.Lock()
	s.breadthConnectInFlight = false
	if ok {
		s.breadthConnectFailStreak = 0
	} else {
		s.breadthConnectFailStreak++
	}
	s.mu.Unlock()
	if ok {
		s.breadthLog.Recover(s.gatewayLogClock())
	}
}

// breadthConnectWarnf reports a bulk-lane dial failure once per episode. A
// gateway that stays down re-triggers this lane on every breadth tick (30 s
// after a transport error, 12 min after a below-threshold pass), and the
// primary lane has already learned what an unthrottled per-attempt WARN does
// to this log: ~50k identical lines over one 13.5 h overnight outage.
//
// The bulk lane shares the primary lane's gateway: while the primary is not
// ready and that gateway's incident is open, a dial is pending or the
// primary session has ended, the failure joins the incident at debug instead
// of adding a second warning (TWS's restart ends both clients at once). A
// ready primary proves the gateway is up, so a failure beside it is the
// lane's own even while the primary's connect still holds the dial slot
// (postConnectSetup dials this lane inline; the pending dial used to claim
// that failure at debug). The lane's own episode follows the duty schedule
// like the primary's incident: the first failure warns on duty and logs INFO
// off duty, repeats stay at debug with a reminder every fifteen minutes, and
// a failure that began off duty warns once when duty begins. A seated lane
// ends the episode (releaseBreadthConnect).
func (s *Server) breadthConnectWarnf(format string, args ...any) {
	detail := fmt.Sprintf(format, args...)
	if !s.gatewaySessionReady() && s.logGatewayDependency(detail) {
		return
	}
	now := s.gatewayLogClock()
	required := s.gatewayLogRequired(now, now)
	emit, count, age := s.breadthLog.ObserveAttention(now, required)
	switch {
	case !emit:
		s.debugf("%s", detail)
	case required:
		s.warnf("%s (observations=%d, duration=%s)", detail, count, age.Round(time.Second))
	default:
		s.infof("%s (observations=%d, duration=%s)", detail, count, age.Round(time.Second))
	}
}

// triggerBreadthConnect starts a background rebuild of the bulk lane if
// the slot is free, dialling whatever endpoint the primary most recently
// resolved. Returns true iff a fresh attempt was started. Never blocks:
// it runs on the breadth fetch hot path.
//
// Reading s.endpoint rather than a remembered one matters for AUTO
// discovery — when the primary migrates from IB Gateway on 4001 to TWS
// on 7496, the bulk lane has to follow it or it dials a dead port
// forever.
func (s *Server) triggerBreadthConnect() bool {
	if s.opend != nil {
		// The breadth lane is an IBKR connector of its own; the engine stays built
		// for its store, and under another broker it never gets a connection.
		return false
	}
	if s.breadth == nil {
		return false
	}
	if !s.claimBreadthConnect() {
		return false
	}
	s.mu.Lock()
	ctx, ep := s.serverCtx, s.endpoint
	s.mu.Unlock()
	go s.breadthConnectFlow(ctx, ep)
	return true
}

// breadthConnectFlow dials the bulk-historical IBKR client and blocks
// until the handshake completes or breadthClientStartBudget elapses.
// The caller must already own the dial slot via claimBreadthConnect;
// this function releases it. postConnectSetup calls it inline (so
// breadth.Run() starts against a settled view of the lane) and
// triggerBreadthConnect calls it on a goroutine.
//
// Any previous connector is torn down first. On a mid-session gateway
// drop the old pointer is non-nil but dead, and leaving it in place
// would leak both the object and its clientID registration — the next
// dial would then collide with itself on cid=16.
//
// The handshake is intentionally synchronous: on the postConnectSetup
// path breadth.Run() launches shortly after on a sibling goroutine and
// would otherwise race a not-yet-ready bulk connector, dropping all 503
// fetches against nil on the first refresh. 12 s mirrors the primary's
// per-candidate budget — long enough for a healthy local gateway, short
// enough to surface a misconfigured second cid promptly.
//
// On failure (collision past MaxClientIDRetries, gateway unreachable,
// handshake timeout) the function logs and returns without setting
// s.breadthConnector. Breadth's refresh sees a nil bulk connector, the
// fetch path re-triggers behind the backoff, and the daemon as a whole
// continues running.
func (s *Server) breadthConnectFlow(ctx context.Context, primaryEp discover.Endpoint) {
	ok := false
	defer func() { s.releaseBreadthConnect(ok) }()

	s.stopBreadthConnector()

	bulkEp := primaryEp
	bulkEp.ClientID = s.cfg.Gateway.BreadthClientIDOrDefault()

	attempter, err := s.newConnector(bulkEp)
	if err != nil {
		s.breadthConnectWarnf("breadth bulk connector: %v", err)
		return
	}

	// Start runs under the budget and returns before the attempt is judged:
	// Stop does nothing while Start is still connecting. Until 2026-12-01 the
	// flow gave up on a slow dial without waiting, the dial seated a session
	// on the lane's client id that nothing owned, and every later dial was
	// refused with 326 until the daemon restarted.
	startCtx, cancelStart := context.WithTimeout(ctx, breadthClientStartBudget)
	startErr := attempter.Start(startCtx)
	timedOut := errors.Is(startCtx.Err(), context.DeadlineExceeded)
	cancelStart()

	if ctx.Err() != nil {
		_ = attempter.Stop()
		return
	}
	if !attempter.IsReady() {
		switch {
		case startErr != nil:
			s.breadthConnectWarnf("breadth bulk connector start: %v", startErr)
		case timedOut:
			s.breadthConnectWarnf("breadth bulk connector: handshake timeout after %s (cid=%d); refresh will use 'no gateway' fallback until next tick", breadthClientStartBudget, bulkEp.ClientID)
		default:
			s.breadthConnectWarnf("breadth bulk connector: not ready after Start (cid=%d); skipping", bulkEp.ClientID)
		}
		_ = attempter.Stop()
		return
	}

	ok = true
	s.mu.Lock()
	s.breadthConnector = attempter
	s.mu.Unlock()
	s.logger.Infof("breadth bulk connector ready (cid=%d, separate 40-msg/sec budget from primary)", bulkEp.ClientID)

	// Wake the scheduler: a rebuilt lane is exactly when a transport-blocked
	// or unconverged refresh should try again, not after its current delay.
	if s.breadth != nil {
		s.breadth.Kick()
	}

	// Seed the bulk lane from the same persisted contract cache that
	// the primary lane was seeded from in postConnectSetup. ConIDs are
	// globally unique so both lanes get the same wire identity for
	// every symbol — no contract resolution churn on the bulk side
	// across daemon restarts. seedFromContractStore is a no-op if the
	// store wasn't successfully loaded.
	s.seedConnectorFromCache(attempter)
}

// stopBreadthConnector tears down the bulk-historical connector if one
// was successfully started. Safe to call when nil. Mirror of
// stopConnector's lifecycle discipline: nil under mu so handlers can't
// observe a half-stopped pointer.
func (s *Server) stopBreadthConnector() {
	s.mu.Lock()
	c := s.breadthConnector
	s.breadthConnector = nil
	s.mu.Unlock()
	if c == nil {
		return
	}
	if err := c.Stop(); err != nil {
		s.logger.Warnf("breadth bulk connector Stop: %v", err)
	}
}

// breadthClientStartBudget bounds the bulk-historical handshake. A var so a
// test can shorten it, as perCandidateConnectBudget.
var breadthClientStartBudget = 12 * time.Second

// contractCacheSaveInterval is how often the background loop reads
// both connectors' contractCache, merges the entries, and writes the
// result to ContractStore. 60s balances transaction cost against the "how much
// recent work would we lose on a crash?" risk; the worst case is one minute of
// resolutions which the next daemon restart re-fetches transparently.
const contractCacheSaveInterval = 60 * time.Second

// seedFromContractStore loads the persisted contract cache from daemon.db
// and seeds the supplied connector with each non-stale entry. Stale
// is defined relative to the current SPX members list: when the members
// hash changed since the last save, entries whose symbol isn't in the
// current list AND isn't one of the well-known seeds get pruned at load —
// they're delisted, renamed, or simply replaced by reconstitution.
// Identities the bulk lane has retired are retired on the connector first.
//
// Also caches the loaded map in s.contractCacheLoaded for
// breadthConnectFlow to seed the bulk lane without a second authority read.
// No-op when contractStore is nil; a missing SQLite document starts cold
// with an empty loaded map.
func (s *Server) seedFromContractStore(c *ibkrlib.Connector) {
	if s.contractStore == nil || c == nil {
		return
	}
	loaded, savedHash, err := s.contractStore.Load()
	if err != nil {
		s.logger.Warnf("contract cache: load: %v (will start cold)", err)
		return
	}
	if loaded == nil {
		s.logger.Infof("contract cache: no daemon.db state yet, starting cold")
		s.contractCacheLoaded = map[string]ibkrlib.ContractDetailsLite{}
		return
	}
	members, _ := spx.MemberList()
	currentHash := ibkrlib.MembersHash(members)
	if savedHash != "" && savedHash != currentHash {
		// SPX reconstituted since the last save. Prune entries whose
		// symbol isn't in the current list — keep the well-known
		// seeds (SPX, VIX, etc.) regardless since they aren't SPX
		// members but are still useful for regime / gamma paths.
		loaded = pruneNonMembers(loaded, members)
		s.logger.Infof("contract cache: SPX members hash changed (%s → %s); pruned to %d current-member entries", savedHash, currentHash, len(loaded))
	}
	s.contractCacheLoaded = loaded
	// A bulk lane that outlived the old primary may hold retirements the
	// store does not show yet (the save runs once a minute); take them
	// before seeding so the new primary does not seed a retired conID.
	s.mu.Lock()
	bulk := s.breadthConnector
	s.mu.Unlock()
	if bulk != nil && bulk != c {
		for sym, conID := range bulk.RetiredContracts() {
			c.RetireContract(sym, conID)
		}
	}
	seeded := 0
	for sym, detail := range loaded {
		if c.SeedContractDetails(sym, detail) {
			seeded++
		}
	}
	s.logger.Infof("contract cache: seeded %d entries from daemon.db", seeded)

	// Option contracts (added in store v2). Expired entries are GC'd
	// at the store layer; whatever remains is still valid for at least
	// today's NY session. Pre-seeds the connector's optionContractCache
	// so the next gamma prewarm finds most strikes already resolved
	// and avoids the 40s-per-fan-out round-trip cost on warm restarts.
	if opts, err := s.contractStore.LoadOptions(); err != nil {
		s.logger.Warnf("contract cache: load options: %v", err)
	} else if seededOpts := c.SeedOptionContracts(opts); seededOpts > 0 {
		s.logger.Infof("contract cache: seeded %d option entries from daemon.db", seededOpts)
	}
}

// seedConnectorFromCache seeds c from the already-loaded
// s.contractCacheLoaded map. Called by breadthConnectFlow when the
// bulk lane comes up; avoids a second authority read and guarantees both
// lanes see the same seed set. No-op if seedFromContractStore hasn't
// run yet (primary connector failed to come up) or if c is nil.
func (s *Server) seedConnectorFromCache(c *ibkrlib.Connector) {
	if c == nil || len(s.contractCacheLoaded) == 0 {
		return
	}
	// The loaded map is the store as it was at the primary's last connect;
	// an identity the primary has since replaced must not be seeded back.
	s.mu.Lock()
	primary := s.connector
	s.mu.Unlock()
	if primary != nil && primary != c {
		for sym, conID := range primary.RetiredContracts() {
			c.RetireContract(sym, conID)
		}
	}
	seeded := 0
	for sym, detail := range s.contractCacheLoaded {
		if c.SeedContractDetails(sym, detail) {
			seeded++
		}
	}
	s.logger.Infof("contract cache: seeded %d entries into bulk connector", seeded)
}

// contractCacheSaveLoop runs for the daemon's lifetime, periodically
// snapshotting both connectors' contractCache and saving the merged
// result to ContractStore. The merge prefers entries from whichever
// connector has them — they're identical when both lanes have
// resolved the same symbol (conIDs are globally unique), and the
// merge picks any one. Returns when ctx is cancelled (daemon shutting
// down); Stop() runs a final saveContractCache after this to capture
// the last minute's work.
func (s *Server) contractCacheSaveLoop(ctx context.Context) {
	t := time.NewTicker(contractCacheSaveInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.saveContractCache()
		}
	}
}

// saveContractCache snapshots both connectors' contractCaches, merges
// them, and writes the result. Errors are logged but not propagated —
// a transient I/O failure shouldn't take the daemon down; the next
// tick retries. Safe to call when ContractStore is nil or when
// neither connector is up (no-op).
func (s *Server) saveContractCache() {
	if s.contractStore == nil {
		return
	}
	// The bulk lane is listed first so the primary lane wins a conflict: the
	// primary is reseeded from this store on every reconnect, while the bulk
	// lane can outlive it holding the startup copy.
	lanes := []*ibkrlib.Connector{s.breadthGatewayConnector(), s.gatewayConnector()}
	retired := map[string]int{}
	for _, c := range lanes {
		if c != nil {
			maps.Copy(retired, c.RetiredContracts())
		}
	}
	snapshots := make([]map[string]ibkrlib.ContractDetailsLite, 0, len(lanes))
	for _, c := range lanes {
		if c == nil {
			continue
		}
		// Carry each lane's retired identities to the other, so a lane
		// that never re-read the symbol drops the stale copy too.
		for sym, conID := range retired {
			c.RetireContract(sym, conID)
		}
		snapshots = append(snapshots, c.SnapshotContracts())
	}
	merged := mergeContractSnapshots(retired, snapshots...)
	// Option contracts come from the primary connector only (gamma's
	// bulk prewarm runs against the primary's option cache). Empty when
	// no prewarm has fired this session — that's fine, SaveRetainingOptions
	// merges them into the stored hints, so an empty map erases nothing.
	options := map[string]ibkrlib.ContractDetailsLite{}
	if primary := s.gatewayConnector(); primary != nil {
		options = primary.SnapshotOptionContracts()
	}
	if len(merged) == 0 && len(options) == 0 {
		return
	}
	members, _ := spx.MemberList()
	hash := ibkrlib.MembersHash(members)
	if err := s.contractStore.SaveRetainingOptions(merged, options, hash); err != nil {
		s.logger.Warnf("contract cache: save: %v", err)
	}
}

// mergeContractSnapshots folds per-lane contract snapshots into the map the
// store persists. A later snapshot wins a conflict. An entry still carrying
// an identity IBKR retired for its symbol is dropped, whichever lane holds it:
// persisting it made every reconnect seed the retired conID, draw code 200 and
// log "Contract identity ... changed" again (2026-12, nineteen repeats).
func mergeContractSnapshots(retired map[string]int, snapshots ...map[string]ibkrlib.ContractDetailsLite) map[string]ibkrlib.ContractDetailsLite {
	merged := map[string]ibkrlib.ContractDetailsLite{}
	for _, snapshot := range snapshots {
		for sym, detail := range snapshot {
			if conID, ok := retired[sym]; ok && conID == detail.ConID {
				continue
			}
			merged[sym] = detail
		}
	}
	return merged
}

// pruneNonMembers returns a new map containing only entries whose
// symbol is in the current SPX members list OR is one of the
// well-known seeds (SPX, VIX, VIX3M, HYG, SPY, USD.JPY — the regime
// dashboard symbols with verified IBKR contracts). Caller uses this to strip delisted / renamed
// tickers from the persisted cache when SPX has reconstituted since
// the last save. The well-known seeds aren't SPX members but are
// still useful for the regime path, so they survive the prune.
func pruneNonMembers(loaded map[string]ibkrlib.ContractDetailsLite, members []string) map[string]ibkrlib.ContractDetailsLite {
	keep := make(map[string]struct{}, len(members)+8)
	for _, m := range members {
		keep[m] = struct{}{}
	}
	for _, sym := range []string{"SPX", "VIX", "VIX3M", "HYG", "SPY", "USD.JPY", "DXY", "NDX"} {
		keep[sym] = struct{}{}
	}
	out := make(map[string]ibkrlib.ContractDetailsLite, len(loaded))
	for sym, detail := range loaded {
		if _, ok := keep[sym]; ok {
			out[sym] = detail
		}
	}
	return out
}

// installSubs wires the per-symbol subscription manager onto s. Called by
// New (production path) and by test helpers that construct *Server directly
// without going through New. The connector closure re-fetches via
// gatewayConnector on each call so a daemon-side reconnect is observed
// without re-registering the manager.
func (s *Server) installSubs() {
	s.subs = newSubManager(func() marketQuotes {
		a := s.brokerReads()
		if a == nil {
			return nil
		}
		return a
	})
}

// Start runs discovery against the configured (possibly partial) gateway,
// opens the IB Gateway connection in the background, listens on the Unix
// socket, and blocks until ctx is cancelled or Stop is called. Returns
// the first fatal error encountered. Returns ErrAlreadyRunning (without
// touching the gateway) if another Canary daemon holds the instance lock.
func (s *Server) Start(ctx context.Context) error {
	if s.simulator {
		if err := checkSimulatorConfig(s.cfg); err != nil {
			return err
		}
		if s.regimeSourcesForTest == nil {
			if s.simulatorShowcase {
				s.regimeSourcesForTest = new(simulatedShowcaseRegimeSources())
			} else {
				s.regimeSourcesForTest = new(simulatedRegimeSources())
			}
		}
	}
	// Resolve [gateway] maintenance_windows before anything else starts: a
	// schedule typo is reported as a config issue, never silently ignored,
	// and the documented IBKR schedule classifies backend-link losses.
	if err := s.resolveMaintenanceWindows(); err != nil {
		return err
	}
	s.configureGatewayRestart()
	releaseStartup, err := dial.LockDaemonStartup(ctx, s.socketPath)
	if err != nil {
		return err
	}
	lock, err := acquireInstanceLock(s.socketPath)
	releaseStartup()
	if err != nil {
		return err
	}
	s.lock = lock
	if err := dial.CheckAutostart(s.socketPath); err != nil {
		lock.Release()
		s.lock = nil
		return err
	}
	// Authority verification (quick_check, foreign keys, a re-hash of every
	// stored payload) runs before the socket exists and scales with desk
	// history, so on a large authority it is effectively the whole pre-socket
	// window. Unlogged it is a silent gap in which a reader — human or the
	// waiting CLI — cannot tell a working daemon from a wedged one.
	authorityStartedAt := time.Now()
	if info, err := os.Stat(s.coreStorePath); err == nil {
		s.logger.Infof("daemon authority: verifying %d MiB before opening the socket", info.Size()>>20)
	}
	if err := s.openCoreStore(ctx); err != nil {
		s.lock.Release()
		s.lock = nil
		return fmt.Errorf("%w; the daemon stays stopped so order safety state cannot roll back; recovery steps: %s", err, storageRecoveryDoc)
	}
	s.logger.Infof("daemon authority: verified in %s", time.Since(authorityStartedAt).Round(time.Millisecond))
	// One daemon per socket holds the lock, so exactly one writer materializes
	// and migrates the policy files. It runs only once the SQLite authority is
	// bound: the managers' rereads journal status transitions, and a journal
	// write before binding would land in the sealed pre-SQLite files.
	s.ensurePolicyFilesOnStart()
	defer func() {
		if err := s.closeCoreStore(); err != nil {
			s.warnf("close daemon authority: %v", err)
		}
	}()

	// Discovery is fast: no probe at all when port+tls are pinned, and
	// 200ms-per-port TCP probes when not. We do this synchronously before
	// the socket comes up so handleStatusHealth can report the endpoint
	// the daemon will be talking to. Failure here only happens when the
	// user left port unpinned AND no IBKR ports respond — we still bring
	// the socket up so `canary status` can render the verdict.
	// Derive a cancellable child of the caller's ctx for background
	// goroutines (reconnect, watchdog). The deferred cancel below ensures
	// any reconnect goroutine launched late by a handler unwinds promptly
	// once Start returns — including the idle-shutdown path where the
	// caller ctx itself isn't cancelled.
	serverCtx, serverCancel := context.WithCancel(ctx)

	s.mu.Lock()
	s.serverCtx = serverCtx
	s.serverCancel = serverCancel
	s.mu.Unlock()
	// Registered after closeCoreStore's defer, so daemon cancellation and any
	// in-flight Regime publication always drain before SQLite is closed.
	defer s.stopServerContextAndWait()
	s.startGatewaySchedule(serverCtx)
	if err := s.attachRegimeSnapshotAuthority(ctx, serverCtx); err != nil {
		s.lock.Release()
		s.lock = nil
		return fmt.Errorf("attach regime snapshot authority: %w", err)
	}
	if err := s.attachAlertShadowAuthority(ctx); err != nil {
		s.lock.Release()
		s.lock = nil
		return fmt.Errorf("attach alert registry authority: %w", err)
	}

	var (
		ep   discover.Endpoint
		derr error
	)
	if s.opend != nil {
		// No IBKR discovery or connect: the client dials OpenD and no other port.
		ep = opendEndpoint(s.cfg)
	} else {
		ep, derr = discover.Resolve(serverCtx, partialFromConfig(s.cfg.Gateway))
	}
	s.mu.Lock()
	s.endpoint = ep
	if derr != nil {
		s.lastConnectError = derr.Error()
	}
	s.mu.Unlock()
	if derr != nil {
		s.logGatewayUnavailable(derr.Error())
	} else {
		s.logger.Infof("Endpoint resolved: %s:%d (port=%s, tls=%v %s, alternates=%v, rejecting=%v)",
			ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	}

	// With AUTO discovery, a startup with no IBKR running ends up with
	// derr != nil; we skip the connect attempt entirely. Triggering
	// reconnect later (via triggerReconnect) will run a fresh discovery
	// once the user starts IBKR. When discovery succeeded, the failover
	// loop below builds and publishes the connector itself — each
	// candidate endpoint gets its own attempter, and s.connector is set
	// to whichever one lands Connected first.
	defer s.stopConnector()
	defer s.stopBreadthConnector()

	if err := s.openSocket(); err != nil {
		s.lock.Release()
		s.lock = nil
		return err
	}
	// closeListener is the load-bearing handoff for both clean and panic
	// shutdown paths: idempotent, mu-guarded, unlinks the socket file via
	// UnixListener.Close. The defer here is the safety net for a panic in
	// acceptLoop's spawn or the idle watcher itself.
	defer s.closeListener()

	s.startedAt = time.Now()
	// A lifecycle marker (internal/loglevel): it reaches the log at any level,
	// so a log check can tell which build wrote the lines that follow.
	s.logger.Infof("canary daemon serving %s (build %s) on %s (gateway=%s:%d, clientID=%d)",
		s.version, buildRevision(), s.socketPath, ep.Host, ep.Port, ep.ClientID)
	s.evaluateRiskPolicyV3Reconciliation()
	s.prunePolicyBackupsAfterStart()
	s.pruneStoreEvidenceAfterStart()
	// Skip the connect goroutine when discovery already failed — there's
	// nothing to connect to. The socket is still up so `canary status`
	// renders the discovery error, and the next request will trigger a
	// rediscover. Claim the initial attempt before exposing the accept loop:
	// an immediately queued status request otherwise sees no ready connector
	// and no attempt in flight, starts reconnectFlow, and races the initial
	// handshake with a second socket using the same client ID.
	if derr == nil && s.opend == nil {
		s.mu.Lock()
		s.connectInFlight = true
		s.mu.Unlock()
	}
	// The canonical Rulebook refresh may immediately need the gateway. Start
	// all daemon-owned read loops only after the initial connect slot is claimed
	// so that read-side demand cannot launch reconnectFlow alongside cold start.
	s.startMacroSources(serverCtx)
	s.startCashSweepBillUniverse(serverCtx)
	s.startRegimeRefreshLoop(serverCtx)
	s.startRulebookCanonicalRefreshLoop(serverCtx)
	s.startBrokerPermissionChecks(serverCtx)
	s.startAlertShadowObservationLoops(serverCtx)
	s.startMarketHistoryRefresh(serverCtx)
	s.startMandateHistoryRefresh(serverCtx)
	s.startLendingMarketRefresh(serverCtx)
	s.startShortInterestRefresh(serverCtx)
	s.startMarketTapeCollection(serverCtx)
	s.startChainRecorder(serverCtx)
	s.startDataHealthChecks(serverCtx)
	s.startOutsideOpenerWatch(serverCtx)
	s.startDataRetentionLoop(serverCtx)
	go s.runCoreStoreRecoveryLoop(serverCtx)
	go s.runAccountPnLAuthorityLoop(serverCtx)
	go s.runAccountIntradayLoop(serverCtx)
	go s.runAnswerPathSupervisor(serverCtx)
	go s.acceptLoop(ctx, s.listener)
	if s.initialAcceptLoopStartedForTest != nil {
		s.initialAcceptLoopStartedForTest()
	}
	if s.opend != nil {
		go s.runOpenDSession(serverCtx)
	} else if derr == nil {
		go s.runConnectAttempt(serverCtx, ep)
	}
	if s.protectionPolicies != nil {
		go s.protectionPolicies.Run(serverCtx, s.logger.Infof)
	}
	if s.rulebookPolicies != nil {
		go s.rulebookPolicies.Run(serverCtx, s.logger.Infof)
	}
	if s.opportunityPolicies != nil {
		go s.opportunityPolicies.Run(serverCtx, s.logger.Infof)
	}
	if s.riskPolicies != nil {
		go s.riskPolicies.Run(serverCtx, s.logger.Infof)
	}
	go s.runFlexFetchLoop(serverCtx)
	go s.runSetupMarkoutLoop(serverCtx)
	go s.runFillQuoteLoop(serverCtx)
	s.startEdgeWorker(serverCtx)
	s.startScorecardWorker(serverCtx)
	s.startFXWorker(serverCtx)
	s.startStressEvaluationLoop(serverCtx)
	if s.tradeProposals != nil {
		s.proposalsStarted.Do(func() {
			go s.tradeProposals.Run(serverCtx)
			if s.simulator {
				// An advance of the simulated clock ends the executor's
				// wall-clock wait at once (simulation.go).
				stop := marketcal.OnSimulatedClockAdvance(s.tradeProposals.Kick)
				context.AfterFunc(serverCtx, stop)
			}
		})
	}
	if s.opportunities != nil {
		s.opportunitiesStarted.Do(func() {
			go s.opportunities.Run(serverCtx)
		})
	}
	// Breadth scheduler launches from postConnectSetup behind a
	// sync.Once — the cold-start bootstrap fan-out depends on a live
	// gateway connector, and launching here would race against the
	// in-flight connect goroutine. Once Run() is up it survives
	// subsequent gateway disconnects via the fetcher's connector
	// thunk.
	s.runIdleWatcher(ctx)

	if s.shutdownStarted != nil {
		s.shutdownStarted()
	}
	s.closeListener()
	return nil
}

// storageRecoveryDoc names the operator steps for a daemon.db or preview-key
// integrity failure at startup; the start error quotes it.
const storageRecoveryDoc = "docs/docs/internals/storage.md#recover-from-a-failed-startup-check"

// partialFromConfig translates a config.Gateway (pointer-fielded user
// input) into the minimal struct discover.Resolve consumes.
func partialFromConfig(g config.Gateway) discover.PartialGateway {
	return discover.PartialGateway{
		Host:     g.HostOrDefault(),
		Port:     g.Port,
		ClientID: g.ClientID,
		Account:  g.Account,
		TLS:      g.TLS,
	}
}

// closeListener closes and forgets the listener under mu. Idempotent.
// On UnixListener, Close also unlinks the socket file.
func (s *Server) closeListener() {
	s.mu.Lock()
	l := s.listener
	s.listener = nil
	s.mu.Unlock()
	if l != nil {
		_ = l.Close()
	}
}

// Stop closes the listener and IBKR connection. Safe to call multiple times.
// A Server that never reached openSocket (e.g. lock contention exit) must
// not touch the socket file — that would unlink the active peer's socket
// and break the running daemon.
func (s *Server) Stop() {
	s.stopDisplay()
	// Notify any live streaming subscribers BEFORE we tear the listener
	// down: emits a daemon_shutdown error frame, lets the consumer render
	// a clean message, and unsubscribes the IBKR market-data lines so the
	// gateway doesn't carry zombie subs across daemon restarts.
	if s.subs != nil {
		s.subs.Close()
	}
	s.mu.Lock()
	for _, c := range s.streams {
		c()
	}
	s.streams = map[string]context.CancelFunc{}
	l := s.listener
	s.listener = nil
	s.mu.Unlock()
	if l != nil {
		_ = l.Close()
		_ = os.Remove(s.socketPath)
	}
	// Stop daemon-owned work before closing its persistence authority. Regime
	// publication is explicitly drained because it performs a SQLite CAS and
	// post-publish projections after an observing RPC may already have gone.
	s.stopServerContextAndWait()
	// Capture the last minute of contract resolutions before tearing
	// the connectors down. The save loop runs every 60s; without this
	// final flush, anything resolved in the trailing tick would be
	// lost across the restart. Best-effort: a save error here just
	// logs, since shutdown shouldn't fail because a disk write
	// couldn't complete.
	s.saveContractCache()

	s.stopConnector()
	s.stopBreadthConnector()
	s.drainSetupCoverage()
	if err := s.closeCoreStore(); err != nil {
		s.warnf("close daemon authority: %v", err)
	}
	if s.lock != nil {
		s.lock.Release()
		s.lock = nil
	}
}

// connectAttempter is the subset of *ibkrlib.Connector that the daemon's
// connect/handshake/failover path needs. *ibkrlib.Connector satisfies it
// structurally; defining the interface here lets the per-candidate
// handshake be unit-tested with a fake that decides per-port whether to
// return Connected, without needing a real TCP server.
type connectAttempter interface {
	Start(ctx context.Context) error
	Stop() error
	IsConnected() bool
	AccountID() string
	BackendLink() ibkrlib.BackendLinkReport
	UsingTLS() bool
	SetMarketDataType(int) error
	RequestAccountUpdates(account string) error
	SubscribeAccountPnL(account string) error
}

type lastErrorReporter interface {
	LastError() string
}

// connectErrorReporter is the optional attempter surface that keeps the
// connect error's wrapping, so the daemon can classify how an attempt
// failed rather than parse its text.
type connectErrorReporter interface {
	LastConnectError() error
}

// sessionStartReporter is the optional attempter surface that says why an
// API session did not start after the Gateway accepted the socket and
// answered the version handshake, and how many messages it sent after
// START_API.
type sessionStartReporter interface {
	SessionStartFailure() (messages int, err error)
}

// sessionStartVerdict is the verdict for an attempt whose Gateway accepted
// the API connection and sent messages after START_API while the session did
// not start: what was observed, never the socket settings the answering
// listener evidently has on. Empty when the attempter reports no such
// failure.
func sessionStartVerdict(a connectAttempter, ep discover.Endpoint) string {
	r, ok := a.(sessionStartReporter)
	if !ok {
		return ""
	}
	messages, err := r.SessionStartFailure()
	if err == nil || messages == 0 {
		return ""
	}
	return fmt.Sprintf("gateway %s:%d accepted the API connection and answered, but the session did not start: %v", ep.Host, ep.Port, err)
}

// newConnector constructs (but does not start) the IBKR connector from
// the supplied endpoint. Returns immediately — no network I/O.
//
// Endpoint is passed in (not read from s.endpoint) because reconnect
// rebuilds the connector against a freshly-resolved endpoint that may not
// yet be the published one — the caller decides which endpoint applies.
//
// EnableTLSFallback comes from the discovery layer, not the raw config:
// pinned tls (true or false) → strict, no fallback (issue #3). Auto →
// fallback enabled so the SDK retries the alternate mode if the primary
// gets no handshake response.
func (s *Server) newConnector(ep discover.Endpoint) (*ibkrlib.Connector, error) {
	if s.opend != nil {
		return nil, errNoIBKRConnector
	}
	conn := ibkrlib.DefaultConfig()
	conn.Host = ep.Host
	conn.Port = ep.Port
	conn.ClientID = ep.ClientID
	conn.Account = ep.Account
	conn.UseTLS = ep.TLS
	conn.EnableTLSFallback = ep.EnableTLSFallback
	// The daemon owns reconnect/failover through triggerReconnect and
	// reconnectFlow. Keep the low-level connection from racing that owner with
	// a second reconnect loop on the same client ID.
	conn.AutoReconnect = false
	conn.ManagedConnectionLogging = true
	conn.FXRateToBase = s.portfolioFootingFXRate

	cc := &ibkrlib.ConnectorConfig{
		PreferredClientID:        ep.ClientID,
		BaseConfig:               conn,
		OpenOrderSnapshotTimeout: s.openOrderSnapshotProtocolTimeout,
	}
	connector := ibkrlib.NewConnector(cc)
	// No order ID at or under a staged order's: a second placeOrder on a
	// line that waits in TWS would change or transmit it.
	connector.RaiseOrderIDFloor(s.stagedOrderIDFloor())
	connector.SetBackendMaintenanceWindows(s.maintenanceWindows)
	connector.SetFarmTransitionLog(&s.farmTransitions)
	connector.SetBackendSessionOpen(func(at time.Time) bool { return s.gatewaySchedule.view.Load().required(at, at) })
	if s.simulator {
		// The portfolio repair's pacing follows the simulator's clock.
		connector.SetAccountUpdatesClock(marketcal.SimulatedNow)
	}
	if s.cfg != nil && s.cfg.Daemon.LogCalendarMode == "scheduled" {
		connector.SetBackendLogRequired(s.gatewayLogRequired)
	}
	return connector, nil
}

// resolveMaintenanceWindows parses [gateway] maintenance_windows once for
// the daemon's lifetime. nil config means IBKR's documented North America
// defaults; an explicit empty list disables the classification.
func (s *Server) resolveMaintenanceWindows() error {
	if s.cfg == nil || s.cfg.Gateway.MaintenanceWindows == nil {
		windows, err := ibkrlib.DefaultIBKRMaintenanceWindows()
		if err != nil {
			return fmt.Errorf("default broker maintenance windows: %w", err)
		}
		s.maintenanceWindows = windows
		return nil
	}
	windows, err := ibkrlib.ParseMaintenanceWindows(s.cfg.Gateway.MaintenanceWindows)
	if err != nil {
		// A schedule typo is reported and the documented IBKR schedule runs:
		// it only annotates backend-link losses, so it never stops the daemon.
		s.addConfigIssue(config.Issue{Key: "gateway.maintenance_windows", Problem: err.Error() + "; IBKR's documented schedule is in force"})
		if windows, err = ibkrlib.DefaultIBKRMaintenanceWindows(); err != nil {
			return fmt.Errorf("default broker maintenance windows: %w", err)
		}
	}
	s.maintenanceWindows = windows
	return nil
}

// buildAttempter is the production attempter factory. Tests replace
// s.attempterFactory to inject fakes without touching the live SDK.
func (s *Server) buildAttempter(ep discover.Endpoint) connectAttempter {
	c, err := s.newConnector(ep)
	if err != nil {
		// A nil connector in this interface would be a typed nil that
		// tryOneHandshake calls. triggerReconnect keeps this path unreachable.
		return refusedAttempter{err}
	}
	return c
}

// refusedAttempter stands in for a connector the backstop refused: every call
// fails, so a path that somehow reached it connects to nothing.
type refusedAttempter struct{ err error }

func (r refusedAttempter) Start(context.Context) error { return r.err }
func (r refusedAttempter) Stop() error                 { return nil }
func (r refusedAttempter) IsConnected() bool           { return false }
func (r refusedAttempter) AccountID() string           { return "" }
func (r refusedAttempter) BackendLink() ibkrlib.BackendLinkReport {
	return ibkrlib.BackendLinkReport{}
}
func (r refusedAttempter) UsingTLS() bool                     { return false }
func (r refusedAttempter) SetMarketDataType(int) error        { return r.err }
func (r refusedAttempter) RequestAccountUpdates(string) error { return r.err }
func (r refusedAttempter) SubscribeAccountPnL(string) error   { return r.err }

// errNoIBKRConnector is the backstop refusal under another broker.
var errNoIBKRConnector = errors.New("this daemon serves another broker and holds no IBKR connector")

// runConnectAttempt is the single entry point for "do one full connect
// flow (including handshake failover across alternates) and clear
// connectInFlight when done" for Server.Start's initial attempt.
// reconnectFlow runs connectWithFailover itself under triggerReconnect's
// goroutine, which clears the same flag. Both paths setting and clearing
// one flag is what makes triggerReconnect's in-flight gate authoritative.
func (s *Server) runConnectAttempt(ctx context.Context, primary discover.Endpoint) {
	defer func() {
		s.mu.Lock()
		connected := s.connector != nil && s.connector.IsReady()
		s.lastReconnectAttemptAt = s.now()
		s.connectInFlight = false
		s.mu.Unlock()
		s.noteReconnectOutcome(ctx, connected)
	}()
	s.connectWithFailover(ctx, primary)
}

// connectWithFailover walks the primary endpoint then each alternate in
// preference order, building a fresh attempter for each and running its
// handshake under the watchdog. The first attempter to land Connected
// wins; it's published as s.connector and post-connect setup runs.
//
// Failover exists because the TCP probe in discover/ is coarse: a port
// can accept connections without its IBKR backend being ready to talk
// (e.g. Gateway is up but not logged in; API checkbox off; mid-startup).
// When both Gateway and TWS are running locally, discovery's preference
// order picks Gateway-live (4001) first, but if its handshake never
// completes, the daemon used to stay degraded forever even though TWS
// on 7496 was sitting right there in Endpoint.Alternates. This loop is
// what finally uses them.
//
// On a healthy primary the loop completes in one iteration. On an
// unhealthy primary, each failed candidate adds roughly pkg/ibkr's
// per-attempt budget (~20s with TLS fallback) before moving on — worst
// case can exceed `canary status`'s 25s budget, in which case the next
// status call surfaces the verdict.
func (s *Server) connectWithFailover(ctx context.Context, primary discover.Endpoint) {
	factory := s.attempterFactory
	if factory == nil {
		// Direct &Server{} construction (legacy tests) leaves the field
		// unset. Default to the production wrapper so the loop is
		// always callable.
		factory = s.buildAttempter
	}

	candidates := []discover.Endpoint{primary}
	for _, port := range primary.Alternates {
		alt := primary
		alt.Port = port
		alt.Alternates = nil
		candidates = append(candidates, alt)
	}

	// rejected collects the candidates whose listener ended the connection
	// before the API handshake, so the exhaustion verdict can be theirs.
	var rejected []discover.RejectedListener
	// refusals collects the process-aware verdicts for candidates whose
	// local port refused the dial, so the exhaustion verdict can be theirs.
	var refusals []string
	// notStarted collects the candidates whose Gateway answered START_API
	// without the session starting: such a listener is up and talking, so
	// the exhaustion verdict is theirs.
	var notStarted []string
	for i, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		if i > 0 {
			// WARN, not INFO: the default log level is WARN, and a port switch is
			// the one fact an operator needs when two IBKR apps are running.
			s.logger.Warnf("Failover: %s:%d did not handshake; trying alternate %s:%d (%d/%d)",
				candidates[i-1].Host, candidates[i-1].Port, cand.Host, cand.Port, i+1, len(candidates))
		}

		a := factory(cand)
		// Publish the candidate so handlers / status see the port the
		// daemon is currently talking to. The type assertion is safe in
		// production (buildAttempter returns *ibkrlib.Connector); test
		// fakes skip the s.connector publish but the loop still drives
		// the per-candidate handshake.
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.loadEntitlementGaps()
			s.mu.Lock()
			memory := s.marketDataMemory
			s.mu.Unlock()
			real.InheritMarketDataMemory(memory)
			for {
				s.mu.Lock()
				expected := s.connector
				s.mu.Unlock()
				// The scheduled view stays published across candidates. Inventory
				// only widens the declaration, so the last view is never quieter
				// than the new session's; clearing it here made every failed dial
				// log at WARN (all night on 2026-10-05).
				if s.withConnectorEvidencePublication(expected, real, func() {
					s.endpoint = cand
					s.lastConnectError = ""
					s.connector = real
					s.connectorEpoch++
				}) {
					break
				}
			}
			s.registerOrderLifecycleJournal(real)
			s.seedReviewedTerminalHoldings(real)
		} else {
			s.mu.Lock()
			s.endpoint = cand
			s.lastConnectError = ""
			s.mu.Unlock()
		}

		connected, rejection, refusal := s.tryOneHandshake(ctx, a, cand)
		if connected {
			s.mu.Lock()
			s.lastHandshakeFailedPort = 0
			s.mu.Unlock()
			s.postConnectSetup(a, cand)
			return
		}
		if rejection != nil {
			rejected = append(rejected, *rejection)
		}
		if refusal != "" {
			refusals = append(refusals, refusal)
		}
		if verdict := sessionStartVerdict(a, cand); verdict != "" {
			notStarted = append(notStarted, verdict)
		}
		if cand.PortOrigin == discover.OriginDiscovered {
			s.mu.Lock()
			s.lastHandshakeFailedPort = cand.Port
			s.mu.Unlock()
		}

		// This candidate failed. Unpublish it under the exclusive evidence
		// boundary before Stop, so callbacks already in flight drain against the
		// still-current identity and any callback in the unpublish-to-Stop window
		// reaches the retained receipt handler and fails closed as stale.
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.withConnectorEvidencePublication(real, nil, func() {
				s.connector = nil
				s.connectorEpoch++
			})
		}
		if err := a.Stop(); err != nil {
			s.logger.Warnf("Failover: stop failed candidate %s:%d: %v", cand.Host, cand.Port, err)
		}
		if real, ok := a.(*ibkrlib.Connector); ok {
			s.forgetOrderLifecycleJournal(real)
		}
	}

	if ctx.Err() != nil {
		return
	}
	// All candidates exhausted. Publish a verdict that names what we
	// tried so `canary status` shows the user the full picture (not just
	// the original probe winner).
	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		names = append(names, fmt.Sprintf("%s:%d", c.Host, c.Port))
	}
	hint := fmt.Sprintf(
		"none of %d discovered endpoint(s) completed TWS handshake (tried %s); confirm the IBKR app you intend to use has 'Enable ActiveX and Socket Clients' on and is logged in",
		len(candidates), strings.Join(names, ", "),
	)
	var rejection *discover.RejectedListener
	sessionNotStarted := false
	if len(rejected) == len(candidates) {
		// Every listener ended the connection before the handshake: the
		// verdict is theirs, not a checkbox IB Gateway does not have.
		hints := make([]string, 0, len(rejected))
		for _, r := range rejected {
			hints = append(hints, r.Hint)
		}
		hint = strings.Join(hints, "; ")
		rejection = &rejected[0]
	} else if len(refusals) == len(candidates) {
		// Every local port refused the dial and the process list explained
		// why: the verdict is that explanation, not the handshake checklist.
		hint = strings.Join(refusals, "; ")
	} else if len(notStarted) > 0 {
		// A Gateway answered and its session did not start: the verdict is
		// what it sent, not the checklist for a listener that stays silent.
		hint = strings.Join(notStarted, "; ")
		sessionNotStarted = true
	}
	if len(refusals) != len(candidates) {
		// Something listened, or a failure was not an explained refusal: no
		// earlier reading of the process list may stretch the next dial.
		s.gatewayApp.reset()
	}
	s.mu.Lock()
	s.lastConnectError = hint
	if rejection != nil {
		s.lastPortRejection = rejection
		s.lastPortRejectionHint = hint
	}
	s.mu.Unlock()
	if sessionNotStarted {
		s.logGatewaySessionNotStarted(hint)
		return
	}
	s.logGatewayUnavailable(hint)
}

// tryOneHandshake runs a single candidate's connect under the watchdog
// and reports whether the attempter ended Connected. On failure it
// publishes the verdict to lastConnectError so `canary status` mid-failover
// shows the truth; when the listener ended the connection before the API
// handshake, the verdict is that listener's and is also returned, so the
// failover loop can advance even when pkg/ibkr's TLS-handshake retry hangs.
// When a local port refused the dial and the IBKR process list explains why,
// that explanation is the verdict and is returned as refusal.
func (s *Server) tryOneHandshake(ctx context.Context, a connectAttempter, ep discover.Endpoint) (connected bool, rejection *discover.RejectedListener, refusal string) {
	candidateCtx, candidateCancel := context.WithTimeout(ctx, perCandidateConnectBudget)
	defer candidateCancel()

	watchdogCtx, watchdogCancel := context.WithCancel(candidateCtx)
	defer watchdogCancel()
	go s.handshakeWatchdog(watchdogCtx, a, handshakeWatchdogDelay, ep)

	err := a.Start(candidateCtx)
	// Outer (daemon) ctx cancelled → shutdown raced with us; exit silently
	// so the surrounding loop's ctx check stops the iteration too.
	if ctx.Err() != nil {
		return false, nil, ""
	}
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		// Per-candidate budget expired with the SDK still in handshake
		// retry. This is the black-hole-TLS path: TCP accepted, TLS
		// ClientHello sent, no ServerHello ever arrived. Publish a
		// candidate-specific timeout hint so the user sees which port
		// burned the budget.
		hint := fmt.Sprintf("gateway %s:%d did not handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, perCandidateConnectBudget)
		s.mu.Lock()
		s.lastConnectError = hint
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, nil, ""
	case err != nil && candidateCtx.Err() != nil:
		// SDK returned a wrapped ctx error (e.g. "tls handshake failed:
		// context deadline exceeded"). Treat as candidate-budget expiry
		// for the same reason as above.
		hint := fmt.Sprintf("gateway %s:%d did not handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, perCandidateConnectBudget)
		s.mu.Lock()
		s.lastConnectError = hint
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, nil, ""
	case err != nil:
		hint := err.Error()
		rejection, isRejected := rejectedListener(ctx, a, err, ep)
		if isRejected {
			hint = rejection.Hint
		} else if classified, ok := s.classifyRefusedDial(ctx, ep, err); ok {
			hint, refusal = classified, classified
		}
		s.mu.Lock()
		s.lastConnectError = hint
		if isRejected {
			s.lastPortRejection, s.lastPortRejectionHint = rejection, hint
		}
		s.mu.Unlock()
		s.logGatewayUnavailable(hint)
		return false, rejection, refusal
	}

	// pkg/ibkr's pool returns success even when the underlying TCP
	// handshake hasn't completed (e.g. gateway unreachable, API socket
	// disabled). Probe IsConnected so we log the truth.
	if !a.IsConnected() {
		hint := connectorLastError(a)
		// A listener that ended the connection before the handshake gets
		// its own verdict: stable text, so the dedupe below holds across
		// cycles, and a hint for the app that owns the port instead of
		// the raw dial, setsockopt or write error the peer's reset left.
		rejection, isRejected := rejectedListener(ctx, a, nil, ep)
		notStarted := ""
		if isRejected {
			hint = rejection.Hint
		} else if notStarted = sessionStartVerdict(a, ep); notStarted != "" {
			hint = notStarted
		} else if classified, ok := s.classifyRefusedDial(ctx, ep, connectorConnectError(a)); ok {
			hint, refusal = classified, classified
		}
		if hint == "" {
			hint = fmt.Sprintf("gateway %s:%d did not complete TWS handshake; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
				ep.Host, ep.Port)
		}
		s.mu.Lock()
		s.lastConnectError = hint
		if isRejected {
			s.lastPortRejection, s.lastPortRejectionHint = rejection, hint
		}
		s.mu.Unlock()
		if notStarted != "" {
			s.logGatewaySessionNotStarted(hint)
		} else {
			s.logGatewayUnavailable(hint)
		}
		return false, rejection, refusal
	}
	if brokerScopeAccountConcrete(ep.Account) {
		// managedAccounts can arrive just after the initial handshake. Stay
		// within the existing candidate budget rather than accepting no identity.
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for strings.TrimSpace(a.AccountID()) == "" {
			select {
			case <-candidateCtx.Done():
				return false, nil, ""
			case <-ticker.C:
			}
		}
		if strings.EqualFold(strings.TrimSpace(a.AccountID()), "All") || accountMismatchesConnected(ep.Account, a.AccountID()) {
			s.mu.Lock()
			s.lastConnectError = "API session does not confirm the configured account"
			s.mu.Unlock()
			return false, nil, ""
		}
	}
	return !a.BackendLink().Down, nil, ""
}

func connectorLastError(a connectAttempter) string {
	reporter, ok := a.(lastErrorReporter)
	if !ok {
		return ""
	}
	return strings.TrimSpace(reporter.LastError())
}

// rejectedListener classifies a failed connect attempt against ep. When the
// listener ended the connection before the API handshake — a reset at the
// dial, a socket option refused on a socket the peer had already shut down,
// a broken pipe on the version descriptor, or an EOF or reset in place of
// the reply — it returns the verdict for the app that owns the port and
// true. startErr is the error Start returned; when Start returned none, the
// attempter's kept connect error is consulted instead.
func rejectedListener(ctx context.Context, a connectAttempter, startErr error, ep discover.Endpoint) (*discover.RejectedListener, bool) {
	err := startErr
	if err == nil {
		err = connectorConnectError(a)
	}
	if !errors.Is(err, ibkrlib.ErrRejectedBeforeHandshake) {
		return nil, false
	}
	// A FIN before any byte reads as EOF; everything else the peer can do
	// to an accepted connection — a reset at the dial, EINVAL on the socket
	// option, a broken pipe on the write — is a reset.
	verdict := discover.ProbeReset
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		verdict = discover.ProbeClosed
	}
	r := discover.DescribeRejectedListener(ctx, ep.Host, ep.Port, verdict)
	return &r, true
}

// rejectingPorts lists the discovered ports whose listener ended the
// probe's connection before reading a byte, for the resolved-endpoint log
// line.
func rejectingPorts(ep discover.Endpoint) []int {
	ports := make([]int, 0, len(ep.Rejections))
	for _, r := range ep.Rejections {
		ports = append(ports, r.Port)
	}
	return ports
}

// gatewayUnavailableError is a read that needs the IBKR connector and has none.
// A daemon serving OpenD never has one, whether or not OpenD is up, so there the
// read is one this broker does not serve.
func (s *Server) gatewayUnavailableError() error {
	if s.opend != nil {
		return errIBKROnly
	}
	return s.sessionUnavailableError()
}

// sessionUnavailableError is a read through the broker seam that found no ready
// session: an outage of whichever broker the daemon serves.
func (s *Server) sessionUnavailableError() error {
	s.mu.Lock()
	lastErr := strings.TrimSpace(s.lastConnectError)
	s.mu.Unlock()
	return s.brokerUnavailable(lastErr)
}

// brokerUnavailable is the unavailable error of this daemon's broker, naming the
// gateway the reader must look at.
func (s *Server) brokerUnavailable(detail string) error {
	base := ibkrlib.ErrIBKRUnavailable
	if s.opend != nil {
		base = errOpenDUnavailable
	}
	if detail == "" {
		return base
	}
	return fmt.Errorf("%w: %s", base, detail)
}

// postConnectSetup runs the best-effort initialization that follows a
// successful handshake (market-data type + account-updates stream).
// Failures here are non-fatal: snapshot data still flows; only the
// streaming mark/value/P&L decoration on positions is degraded.
func (s *Server) postConnectSetup(a connectAttempter, ep discover.Endpoint) {
	s.mu.Lock()
	s.lastConnectError = ""
	s.lastPortRejection, s.lastPortRejectionHint = nil, ""
	// A completed handshake ends the outage: clear the reconnect backoff so a
	// later drop reconnects immediately instead of inheriting an escalated
	// quiet period (same reasoning as the gamma resetRetryBackoff below).
	s.reconnectFailStreak = 0
	s.gatewayApp.reset()
	s.mu.Unlock()
	s.logGatewayRecovered()
	s.logger.Infof("Connected to IB Gateway %s:%d (clientID=%d, tls=%v)",
		ep.Host, ep.Port, ep.ClientID, a.UsingTLS())

	// Default to type 2 (frozen-aware): IBKR returns live ticks for
	// entitled symbols during market hours and the last-known close
	// otherwise. Snapshot requests reliably terminate with
	// tickSnapshotEnd this way; pure live (type 1) can leave snapshots
	// hanging when the market is closed.
	if err := a.SetMarketDataType(2); err != nil {
		s.logger.Warnf("SetMarketDataType(frozen) failed: %v", err)
	}
	// One bounded read of the application's settings per session, on its own
	// socket once the main session has settled, so `canary status` can say
	// in plain words which settings differ from what Canary needs.
	go s.observeGatewaySetup(s.serverCtx)
	// A fresh handshake is the one event after which a previously
	// silent shortable feed (tick 236) can plausibly start delivering —
	// drop the market-events absence memory so the next snapshot
	// re-probes every held symbol. Same reasoning for the gamma retry
	// backoff: a farm outage ends with a reconnect, so the first compute
	// after one shouldn't sit out an escalated quiet period.
	if s.marketEvents != nil {
		s.marketEvents.clearShortableAbsence()
	}
	if s.zeroGamma != nil {
		s.zeroGamma.resetRetryBackoff()
	}
	if s.regimeSnapshots != nil {
		s.regimeSnapshots.allowRefreshNow()
	}
	// Start the streaming account+portfolio subscription so position
	// rows carry live mark/value/P&L. The discovered session account can
	// be the aggregate "All" (or a multi-account list); those are not
	// account codes — TWS rejects them with error 321 and the portfolio
	// stream never starts, leaving positions empty for the entire daemon
	// lifetime (observed 2026-06-11). Prefer a concrete session account,
	// then the concrete scope account (config pin), then let the
	// connector resolve its bound code.
	account := strings.TrimSpace(ep.Account)
	if !brokerScopeAccountConcrete(account) {
		account = s.currentBrokerStateScope().Account
	}
	if !brokerScopeAccountConcrete(account) {
		account = ""
	}
	if err := a.RequestAccountUpdates(account); err != nil {
		s.logger.Warnf("RequestAccountUpdates failed (positions will lack marks): %v", err)
	}
	// Subscribe to the account-level Daily P&L stream (TWS msg 94). Failure
	// is non-fatal: account.summary keeps working without daily fields,
	// and per-position daily lookups still degrade gracefully because the
	// connector cache returns nil pointers on miss. Empty account means
	// neither the session nor the discover/config path yielded a concrete
	// one — skip the call entirely since reqPnL requires an account.
	if account != "" {
		if err := a.SubscribeAccountPnL(account); err != nil {
			s.logger.Warnf("SubscribeAccountPnL failed (account.summary will lack daily P&L): %v", err)
		}
	}

	// Load the persisted contract cache and seed the primary connector
	// BEFORE prewarm / breadth / gamma fire. Every cache hit here is
	// an IBKR rate-limit-bucket token saved: without persistence, each
	// daemon restart re-resolves all 503 SPX members + the 6 regime
	// seeds, draining IBKR's per-account reqContractDetails bucket
	// over and over. The members-hash check prunes stale entries when
	// SPX has reconstituted since the last save — added members fall
	// through to fresh resolution via the normal path.
	s.seedFromContractStore(s.connector)
	s.registerOrderLifecycleJournal(s.connector)

	// Order-journal broker reconcile: a settle-delayed one-shot on EVERY
	// successful (re)connect — each reconnect is exactly when a terminal
	// callback may have been missed — plus a Once-gated standing loop.
	// Both live off serverCtx so daemon shutdown stops them.
	if s.serverCtx != nil {
		s.kickEdgeRebuild()
		go func(ctx context.Context) {
			select {
			case <-ctx.Done():
			case <-s.after(orderReconcileConnectDelay):
				s.reconcileOrderJournalWithBroker(ctx)
			}
		}(s.serverCtx)
		s.orderReconcileLoopStarted.Do(func() {
			go s.runOrderReconcileLoop(s.serverCtx)
		})
	}

	// Spawn the periodic save loop. Guarded by contractCacheSaveStarted
	// so reconnect-driven postConnectSetup re-runs don't multiply the
	// goroutine. The loop runs for the daemon's lifetime, picking up
	// new resolutions from both connectors every minute.
	if s.contractStore != nil && s.serverCtx != nil {
		s.contractCacheSaveStarted.Do(func() {
			go s.contractCacheSaveLoop(s.serverCtx)
		})
	}

	// Pre-warm contract-details cache for the regime-dashboard symbols
	// in the background. Without this the first regime call after startup
	// races its parallel fetchers against fresh contract resolution —
	// confirmed observed at v0.22.0, with five fetchers then: the first
	// cold call returned with hyg_50dma and weekly_change_pct missing; the
	// second call (caches warm) returned all fields. Pre-warming
	// eliminates the variance without changing the regime request path.
	//
	// Sentinel set HERE (before `go`), not inside the goroutine: a
	// status RPC arriving in the brief window between this function
	// returning and the goroutine being scheduled would otherwise see
	// Connected=true but no background tasks. The goroutine's deferred
	// Store(false) is the load-bearing clear.
	s.regimePrewarming.Store(true)
	go s.prewarmRegimeSymbols()

	// Stand up the dedicated bulk-historical IBKR client BEFORE
	// launching breadth.Run(). The scheduler's cold-start bootstrap
	// fan-outs 500 historical-bar fetches and would otherwise read
	// nil from breadthGatewayConnector on every leg until the bulk
	// handshake lands. Synchronous start (12-s ceiling) blocks
	// postConnectSetup briefly; in exchange, breadth.Run() launches
	// with a guaranteed-or-nil view of the bulk connector.
	//
	// Runs on EVERY successful primary handshake, not once per process.
	// A reconnect is the moment the bulk lane most needs rebuilding:
	// whatever killed the primary's socket almost always killed cid=16
	// alongside it. claimBreadthConnect makes the repeat a no-op when
	// the lane is already healthy, which is what the old sync.Once was
	// really there to guarantee.
	//
	// The 12-s ceiling therefore now bounds reconnects too, not just
	// the first connect. It only binds when the second cid cannot be
	// seated at all; a healthy local gateway seats it in about a
	// second, which is what the reconnect path actually costs.
	if s.breadth != nil && s.serverCtx != nil && s.claimBreadthConnect() {
		s.breadthConnectFlow(s.serverCtx, ep)
	}

	// Launch the breadth scheduler now that the gateway has handshaken.
	// The cold-start bootstrap inside Run() fan-outs 500 historical-bar
	// fetches via the bulk connector started above and would fail-and-
	// poison the cache if either connector weren't ready yet (v0.27.0
	// regression — see engine.finalise's minimum-coverage guard). The Once
	// guard means a reconnect-driven second postConnectSetup is a no-op
	// rather than spawning a duplicate scheduler loop.
	//
	// MarkPendingBootstrap is called BEFORE `go` so a status RPC arriving
	// in the goroutine-spawn window sees breadth-spx in BackgroundTasks
	// when a bootstrap Refresh is about to fire. No-op when the cached
	// snapshot is fresh enough that Run() would skip straight to the
	// daily-tick wait — so the flag never sticks.
	if s.breadth != nil && s.serverCtx != nil {
		s.breadthStarted.Do(func() {
			s.breadth.MarkPendingBootstrap()
			go s.breadth.Run(s.serverCtx)
		})
	}

	// Launch the runtime members refresher alongside the breadth
	// scheduler. The refresher's Run() no-ops immediately when the
	// pin gates fire — keeps the start path uniform regardless of
	// config. Once-guarded so reconnect-driven second postConnectSetup
	// is a no-op rather than spawning a duplicate ticker loop.
	if s.membersRefresher != nil && s.serverCtx != nil {
		s.membersRefresherStarted.Do(func() {
			go s.membersRefresher.Run(s.serverCtx)
		})
	}

	// Prewarm dealer zero-gamma for the first brief/rulebook/app consumer.
	// The Once gates the initial kick; kickOrJoin only acquires the in-flight
	// compute synchronously and does not wait for completion.
	if s.zeroGamma != nil && s.serverCtx != nil {
		s.gammaStarted.Do(func() {
			s.prewarmZeroGamma(s.serverCtx)
		})
		s.gammaRefreshStarted.Do(func() {
			go s.runGammaRefreshLoop(s.serverCtx)
		})
	}
	// Kick the proposal engine for an immediate refresh now that the
	// session is handshaken and RequestAccountUpdates (above) has started
	// the portfolio stream. Without this a reconnect after an outage
	// leaves the protection panel serving the stale snapshot until the
	// backed-off timer fires (observed 2026-06-12: gateway back at 10:53,
	// panel recovered 10:59:15). Ordered last so the kicked refresh races
	// as little of the post-handshake setup as possible; the engine's
	// positions_pending guard covers the residual window where the
	// portfolio burst hasn't landed yet.
	s.tradeProposals.Kick()
	if s.opportunities != nil {
		s.opportunities.Kick()
	}

	// Latch the postConnectSetup-done barrier. handleStatusHealth gates
	// its Connected field on this so a status RPC arriving in the brief
	// window between c.ready flipping true (set by the connection read
	// loop in pkg/ibkr) and the synchronous sentinel-setting above
	// finishing reports Connected=false — the CLI keeps polling and the
	// first user-visible response shows the full background-task list.
	s.seedSimulatedEvidence()
	s.postConnectSetupDone.Store(true)
	s.wakeRegimeRefreshOnBrokerReady()
	// The evaluator starts before the gateway handshake so daemon startup never
	// depends on an app process. Wake it now that account and portfolio streams
	// have been requested; a later Regime publication supplies another
	// coalesced wake after market authority advances.
	s.wakeStressEvaluation()
}

// prewarmZeroGamma kicks the first dealer zero-gamma compute of a
// daemon's lifetime so the first regime snapshot or gamma.zero_spx read
// doesn't block on the cold compute. Mirrors handleGammaZeroSPX's
// compute closure construction (connector + normalized default params
// + production leg fetcher) so the prewarm result and a subsequent
// user-triggered compute are interchangeable from the cache's
// perspective.
//
// No sequencing against breadth: with breadth running on a dedicated
// bulk-historical client (separate clientID, separate rate-limit
// budget), the two fan-outs no longer share the primary's 40-msg/sec
// or 60-historical/10-min budgets. Gamma can prewarm concurrently
// with breadth's cold-start refresh and still finish in its normal
// ~20 s wall-clock.
//
// Returns silently on connector unavailability — postConnectSetup
// runs after handshake so the connector is normally ready, but a
// race against immediate disconnect shouldn't crash startup. The
// next user-triggered kickOrJoin will kick the compute instead.
func (s *Server) prewarmZeroGamma(ctx context.Context) {
	s.kickZeroGamma(ctx, "startup")
}

const gammaRefreshPollInterval = time.Minute

func (s *Server) runGammaRefreshLoop(ctx context.Context) {
	ticker := time.NewTicker(gammaRefreshPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if gammaClassifySession(time.Now()) == rpc.SessionClosed {
			continue
		}
		s.kickZeroGamma(ctx, "scheduler")
	}
}

func (s *Server) kickZeroGamma(ctx context.Context, caller string) {
	c := s.gatewayConnector()
	if c == nil {
		if !s.logGatewayDependency("gamma gateway connector unavailable, skipping compute") {
			s.logger.Warnf("gamma %s: gateway connector unavailable, skipping compute", caller)
		}
		return
	}
	params := normalizeGammaParams(rpc.GammaZeroParams{})
	// Startup prewarm builds the canonical combined cache so the first
	// user-driven gamma.zero_spx read (default scope) hits ready instead of
	// kicking another multi-minute fan-out. computeGammaCombined holds
	// SPY then SPX serially via runUnderlyingPhase, and degrades to
	// SPY-only with a structured warning when SPX is unreachable (or to
	// SPX-only when SPY is) — the same path the handler uses for
	// scope="spy+spx". Refcounted
	// Holds via subManager so a concurrent regime snapshot on either
	// symbol is safe.
	compute := func(bgCtx context.Context, prog *atomic.Int32) (*rpc.GammaZeroComputed, error) {
		return computeGammaCombined(bgCtx, s, c, params, prog)
	}
	if _, fresh := s.zeroGamma.kickOrJoin(ctx, rpc.GammaZeroScopeCombined, time.Now(), computeETA, compute); fresh {
		s.logger.Infof("gamma %s: kicked compute (scope=combined)", caller)
	}
}

// regimeSymbolSeed is the static fallback used by prewarmRegimeSymbols
// when the gateway's reqContractDetails is unresponsive (per-account
// rate limit, post-restart cold state, or any other transient
// silence). These conIDs identify the spot instruments by their IBKR
// contract identity, which is stable across years for spot ETFs/FX/CBOE
// indices — observed unchanged in the daemon log over weeks. A live
// gateway response always wins over a seeded value (the
// SeedContractDetails guard refuses to overwrite a non-zero entry), so
// the seed is purely a fallback for the broken-gateway case. If IBKR
// ever renumbers one of these (extremely rare for spot instruments),
// the only symptom is the regime row's historical-derived field going
// stale until someone updates the constant.
var regimeSymbolSeed = map[string]ibkrlib.ContractDetailsLite{
	"VIX":     {Symbol: "VIX", ConID: 13455763, Exchange: "CBOE", PrimaryExch: "CBOE"},
	"VIX3M":   {Symbol: "VIX3M", ConID: 47511905, Exchange: "CBOE", PrimaryExch: "CBOE"},
	"HYG":     {Symbol: "HYG", ConID: 43652089, Exchange: "SMART", PrimaryExch: "ARCA"},
	"SPY":     {Symbol: "SPY", ConID: 756733, Exchange: "SMART", PrimaryExch: "ARCA"},
	"USD.JPY": {Symbol: "USD", ConID: 15016059, Exchange: "IDEALPRO", PrimaryExch: "IDEALPRO"},
	// SPX anchors the zero-gamma compute (Indicator 4). Without a
	// seeded underlying conID, the compute's first step — fetching
	// the option chain — can stall on the same reqContractDetails
	// silence that blocks the historical fetchers above.
	"SPX": {Symbol: "SPX", ConID: 416904, Exchange: "CBOE", PrimaryExch: "CBOE"},
}

// prewarmRegimeSymbols populates the connector's contract-details
// cache for the verified regime-dashboard symbols so the first
// user-initiated regime call's historical fetches don't depend on a
// fresh reqContractDetails round-trip.
//
// Two layers, applied in order:
//
//  1. Seed each symbol from regimeSymbolSeed (above) — fast and works
//     even when the gateway's reqContractDetails is silent (rate
//     limit, cold state). Without this the seed, a slow / wedged
//     reqContractDetails leaves hyg_50dma and weekly_change_pct
//     missing for the entire daemon lifetime.
//
//  2. Fire FetchContractDetails in parallel anyway. On a healthy
//     gateway the live response overwrites the seed in
//     SeedContractDetails' caller (the cleanup goroutine's "ConID==0
//     can be overwritten" guard ensures live wins over seed). On a
//     degraded gateway the live request times out at 30 s but the
//     seed remains in place, and the regime row still ranks.
//
// USD.JPY normalises to the IDEALPRO FX-pair contract via the same
// classifySymbol path the regime USD/JPY fetcher uses; the seed entry
// is keyed on the dotted-pair form so the look-up matches.
func (s *Server) prewarmRegimeSymbols() {
	// Clear the sentinel on every exit path. The matching Set is in the
	// caller (postConnectSetup) BEFORE the `go` so a status RPC arriving
	// during the goroutine-spawn window sees the in-flight prewarm.
	// The connector nil-return below depends on this defer running.
	defer s.regimePrewarming.Store(false)
	c := s.gatewayConnector()
	if c == nil {
		return
	}
	syms := []string{"VIX", "VIX3M", "HYG", "SPY", "USD.JPY", "SPX"}
	for _, sym := range syms {
		if seed, ok := regimeSymbolSeed[sym]; ok {
			c.SeedContractDetails(sym, seed)
		}
	}
	var wg sync.WaitGroup
	for _, sym := range syms {
		wg.Go(func() {
			// 30 s budget per symbol. Empirically a healthy
			// weekday gateway resolves contract details in well
			// under a second; weekend/frozen state can stretch
			// past 20 s for some symbols (observed: HYG at 21 s
			// post-connect). The pre-warm goroutine is
			// fire-and-forget and doesn't gate any user-facing
			// path, so a generous budget here is cheap and the
			// payoff (first regime call lands without 5-way
			// contract-resolve contention) is real.
			if _, err := c.FetchContractDetails(sym, 30*time.Second); err != nil {
				s.logger.Warnf("regime pre-warm: %s contract details: %v (using seeded conID)", sym, err)
			}
		})
	}
	wg.Wait()
	s.logger.Infof("regime pre-warm: contract cache primed for %v", syms)
}

// handshakeWatchdog publishes a degraded-state hint to lastConnectError if
// the gateway hasn't connected by `delay`. Tests drive it with a fake
// attempter.
//
// The gate (s.lastConnectError == "") avoids clobbering a real error that
// the main path may have already set. The success branch in
// connectWithFailover clears the hint when the connect eventually
// lands (e.g. via the SDK's TLS fallback retry) — so the watchdog is
// informational only, not authoritative.
//
// A Gateway that accepted the API connection and answered while the session
// did not start gets what it sent as the hint. The silent-listener checklist
// blamed the Gateway's settings all evening on 2026-10-19 while the Gateway
// sent thirteen startup messages and the ten-message startup read failed.
func (s *Server) handshakeWatchdog(ctx context.Context, a connectAttempter, delay time.Duration, ep discover.Endpoint) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(delay):
	}
	if a.IsConnected() {
		return
	}
	hint := sessionStartVerdict(a, ep)
	notStarted := hint != ""
	if !notStarted {
		hint = fmt.Sprintf(
			"gateway %s:%d not responding to TWS handshake within %s; check IB Gateway is running and 'Enable ActiveX and Socket Clients' is on",
			ep.Host, ep.Port, delay,
		)
	}
	s.mu.Lock()
	if s.lastConnectError == "" {
		s.lastConnectError = hint
	}
	s.mu.Unlock()
	if notStarted {
		s.logGatewaySessionNotStarted(hint)
		return
	}
	s.logGatewayUnavailable(hint)
}

// reconnectBackoffBase / reconnectBackoffMax bound the quiet period between
// reconnect attempts. The cap is deliberately below the CLI's
// handshakeWaitBudget (25s) so a user moving IBKR from Gateway to TWS still
// recovers within a single `canary status` invocation.
const (
	reconnectBackoffBase = time.Second
	reconnectBackoffMax  = 15 * time.Second
)

// reconnectBackoff converts a consecutive-failed-reconnect count into the
// minimum spacing before the next attempt may start: 1s, 2s, 4s, 8s, then
// capped at reconnectBackoffMax. Reconnection is demand-driven — every read
// handler that finds the connector down calls triggerReconnect, and a dead
// gateway refuses the dial instantly, so without this gate a multi-hour
// outage retries as fast as callers poll (~2.6/s → 66,900 attempts over a 7h
// outage, observed 2026-07-08, each emitting an identical connect-failure
// line). Mirrors gammaRetryBackoff. The d <= 0 branch guards shift overflow
// on absurd streaks.
func reconnectBackoff(streak int) time.Duration {
	if streak <= 1 {
		return reconnectBackoffBase
	}
	d := reconnectBackoffBase << (streak - 1)
	if d <= 0 || d > reconnectBackoffMax {
		return reconnectBackoffMax
	}
	return d
}

// reconnectAllowed reports whether enough quiet time has elapsed since the
// last reconnect attempt to start another, given the current consecutive-
// failure streak. streak 0 is always allowed so a fresh gateway drop
// reconnects immediately; the spacing is measured from attempt start, so a
// slow handshake already counts as its own quiet period. Caller must hold
// s.mu. Mirrors gammaSlot.retryAllowed.
func (s *Server) reconnectAllowed(now time.Time) bool {
	if s.reconnectFailStreak == 0 {
		return true
	}
	return now.Sub(s.lastReconnectAttemptAt) >= s.gatewayApp.quietPeriod(s.reconnectFailStreak)
}

// triggerReconnect launches a rediscover+reconnect attempt in a
// background goroutine if (a) no connect attempt is already in flight,
// (b) the daemon is not already healthy (or AUTO discovery is due to look
// for another listener after a lost backend link), and (c) the reconnect
// backoff's quiet period has elapsed. Returns true iff a fresh attempt
// was started.
//
// The motivation is the AUTO discovery flow: discovery only ran once at
// daemon startup, and after a failed handshake the endpoint stayed pinned
// to the original probe winner forever. If the user closes IB Gateway
// (4001) and starts TWS (7496) instead, the daemon would render
// "degraded — gateway not connected" against 4001 indefinitely. Calling
// this from `gatewayConnector()` and from `handleStatusHealth` means each
// new request kicks off a rediscover, picks up the new listener, and
// recovers without a daemon restart.
//
// We clear lastConnectError when claiming the in-flight slot so the
// existing CLI status loop (which polls until either Connected or
// LastError != "") treats the recovery attempt as "in flight" and waits
// for a verdict — exactly the same UX as the initial connect path.
func (s *Server) triggerReconnect() bool {
	if s.opend != nil {
		// The one gate for all six callers: reconnectFlow probes the IBKR ports
		// before any connector exists, so it must never start under another broker.
		return false
	}
	s.mu.Lock()
	if s.connectInFlight {
		s.mu.Unlock()
		return false
	}
	// IsReady, not IsConnected: TCP-up is not enough. If the connector
	// landed in the {ready=false, conn=true} state (handlers cleared
	// during a transient gateway hiccup), we must re-establish — and the
	// only way out is to tear the old TCP socket down in reconnectFlow.
	if s.connector != nil && s.connector.IsReady() &&
		!autoBackendRediscoveryDue(s.cfg.Gateway.Port != nil, s.connector.BackendLink(), s.now()) {
		s.mu.Unlock()
		return false
	}
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		// Server.Start hasn't run yet, the daemon has already begun
		// shutting down, or this Server was constructed outside the
		// normal lifecycle (e.g. in a test that doesn't go through
		// Start). Nothing to do.
		s.mu.Unlock()
		return false
	}
	// Backoff gate: while the gateway is down every read handler that funnels
	// through gatewayConnector() calls this, and a refused dial returns
	// instantly, so absent a throttle the retries flood the log. Skip (never
	// sleep — this runs on the request hot path) while inside the current
	// failure streak's quiet period; the next poll after it elapses starts the
	// real attempt.
	now := s.now()
	if !s.reconnectAllowed(now) {
		s.mu.Unlock()
		return false
	}
	s.connectInFlight = true
	s.lastReconnectAttemptAt = now
	s.lastConnectError = ""
	s.gatewayApp.consumeAppeared()
	ctx := s.serverCtx
	s.mu.Unlock()

	go func() {
		defer func() {
			s.mu.Lock()
			s.connectInFlight = false
			s.mu.Unlock()
		}()
		s.reconnectFlow(ctx)
	}()
	return true
}

// reconnectFlow tears down any existing connector, re-runs port
// discovery, builds a fresh connector against whichever endpoint the
// probe winner produces, and runs the handshake. Caller must have
// already claimed connectInFlight; this function does not manage the
// flag itself (the goroutine wrapper in triggerReconnect does).
//
// Tearing down the old connector is required: pkg/ibkr's pool can't be
// "restarted" against a different host/port, and we may genuinely need
// to switch (e.g. GW on 4001 → TWS on 7496). Stop is idempotent and
// safe even when the old connector never finished its first handshake.
// The one exception: when a ready connector only lost its backend link
// under AUTO discovery, the flow first looks for another listener and
// returns without tearing anything down when there is none or the link
// has come back meanwhile.
func (s *Server) reconnectFlow(ctx context.Context) {
	s.mu.Lock()
	old, oldEndpoint := s.connector, s.endpoint
	s.mu.Unlock()
	// A local API can keep answering after losing its broker login. In Auto,
	// try another listener first; do not tear down the only remaining socket.
	var ep discover.Endpoint
	var derr error
	backendFailover := old != nil && old.IsReady() &&
		autoBackendRediscoveryDue(s.cfg.Gateway.Port != nil, old.BackendLink(), s.now())
	if backendFailover {
		ep, derr = discover.Resolve(ctx, partialFromConfig(s.cfg.Gateway))
		var alternate bool
		ep, alternate = preferAlternateEndpoint(ep, oldEndpoint.Port)
		if derr != nil || !alternate {
			s.noteReconnectOutcome(ctx, false)
			return
		}
		if !old.BackendLink().Down {
			return
		}
	}
	// A set-up session that ended is the incident this daemon owns: one line
	// with the cause opens it here, and postConnectSetup's recovery line
	// closes it; both follow the duty schedule. The wire layer logs the loss
	// at debug (ManagedConnectionLogging). A backend failover is announced by
	// the connector (1100), and a session the answer-path supervisor dropped
	// was announced there. Until 2026-10-08 the wire layer warned three times
	// per client instead, off duty included, and no incident line existed.
	if old != nil && !old.IsReady() && s.postConnectSetupDone.Load() {
		if cause := old.SessionLossCause(); !errors.Is(cause, errAnswerPathRedial) {
			detail := "IBKR API session lost"
			if cause != nil {
				detail += ": " + cause.Error()
			}
			s.logGatewayUnavailable(detail)
		}
	}
	s.withConnectorEvidencePublication(old, nil, func() {
		s.connector = nil
		s.connectorEpoch++
	})
	if old != nil {
		memory := old.ExportMarketDataMemory()
		s.mu.Lock()
		s.marketDataMemory = memory
		s.mu.Unlock()
		s.persistEntitlementGaps(memory)
		if err := old.Stop(); err != nil {
			s.logger.Warnf("Reconnect: stop old connector: %v", err)
		}
		s.forgetOrderLifecycleJournal(old)
	}

	if !backendFailover {
		ep, derr = discover.Resolve(ctx, partialFromConfig(s.cfg.Gateway))
		if derr == nil {
			ep = s.demoteHandshakeFailedPort(ep)
		}
	}
	if derr == nil {
		if warning, log := s.noteMultipleListeners(ep); log {
			s.logger.Warnf("%s", warning)
		}
	}
	endpointSig := fmt.Sprintf("%s:%d tls=%v", ep.Host, ep.Port, ep.TLS)
	s.mu.Lock()
	s.endpoint = ep
	if derr != nil {
		s.lastConnectError = derr.Error()
	}
	// Dedupe the "endpoint resolved" INFO: with a pinned port this resolves to
	// the same endpoint every reconnect cycle, so log once per changed endpoint
	// and demote identical repeats to Debug. Captured under the lock as a local
	// so the log decision can't race a concurrent reconnect.
	endpointChanged := false
	if derr == nil {
		endpointChanged = s.lastEndpointResolvedSig != endpointSig
		s.lastEndpointResolvedSig = endpointSig
	}
	s.mu.Unlock()
	if derr != nil {
		// Nothing listened on any local candidate port. The discovery error
		// already carries the process-aware wording; the classification
		// only sets the pacing.
		_, _ = s.classifyClosedLocalPort(ctx, ep)
		// Failed discovery participates in the same episode as handshakes.
		s.logGatewayUnavailable(derr.Error())
		s.noteReconnectOutcome(ctx, false)
		return
	}
	const endpointFormat = "Reconnect: endpoint resolved: %s:%d (port=%s, tls=%v %s, alternates=%v, rejecting=%v)"
	if endpointChanged {
		s.logger.Infof(endpointFormat, ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	} else {
		s.logger.Debugf(endpointFormat, ep.Host, ep.Port, ep.PortOrigin, ep.TLS, ep.TLSOrigin, ep.Alternates, rejectingPorts(ep))
	}

	s.connectWithFailover(ctx, ep)
	// connectWithFailover publishes a ready connector on success (and
	// postConnectSetup zeroes the streak); if we are still not ready this
	// cycle failed — bump the streak so triggerReconnect's backoff paces the
	// next attempt.
	s.mu.Lock()
	connected := s.connector != nil && s.connector.IsReady()
	s.mu.Unlock()
	s.noteReconnectOutcome(ctx, connected)
}

// demoteHandshakeFailedPort moves the port that failed the previous cycle's
// handshake behind its alternates. Discovery orders listeners by port number,
// so an IB Gateway left at its login screen on 4001 would otherwise be tried
// before the TWS that holds the login on 7496, every cycle, for the full
// handshake budget. A pinned port and a sole listener are left alone.
func (s *Server) demoteHandshakeFailedPort(ep discover.Endpoint) discover.Endpoint {
	s.mu.Lock()
	failed := s.lastHandshakeFailedPort
	s.mu.Unlock()
	if failed == 0 {
		return ep
	}
	demoted, _ := preferAlternateEndpoint(ep, failed)
	return demoted
}

// noteMultipleListeners returns the one-time warning that more than one local
// IBKR API port answered the probe. IBKR grants one login per user, so two
// listeners mean one app is signed in and the other is waiting at its login
// screen; the daemon can only find out which by handshaking. The warning
// repeats only when the set of listeners changes, and clears when it shrinks
// to one so a later recurrence is reported again.
func (s *Server) noteMultipleListeners(ep discover.Endpoint) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ep.PortOrigin != discover.OriginDiscovered || len(ep.Alternates) == 0 {
		s.lastMultiListenerSig = ""
		return "", false
	}
	ports := append([]int{ep.Port}, ep.Alternates...)
	sig := fmt.Sprintf("%s %v", ep.Host, ports)
	if sig == s.lastMultiListenerSig {
		return "", false
	}
	s.lastMultiListenerSig = sig
	return fmt.Sprintf("Two IBKR API listeners on %s (ports %v): IBKR allows one login per user, so one app holds the session and the other is waiting at its login screen. Trying %d first and the rest on handshake failure; quit the app you are not using to avoid a handshake wait on every reconnect.", ep.Host, ports, ep.Port), true
}

// noteReconnectOutcome records the result of a reconnect cycle for the backoff
// gate: a failed cycle bumps reconnectFailStreak so triggerReconnect paces the
// next attempt. A successful handshake is handled by postConnectSetup, which
// zeroes the streak; a cycle cut short by daemon shutdown is ignored. Caller
// must not hold s.mu.
func (s *Server) noteReconnectOutcome(ctx context.Context, connected bool) {
	if connected || ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	s.reconnectFailStreak++
	s.mu.Unlock()
}

// stopConnector tears down the IBKR connector and forgets it. Idempotent.
// It unpublishes the connector under s.mu (and its evidence boundary)
// before calling Stop, so handlers reading s.connector via
// gatewayConnector() never receive a connector mid-Stop.
func (s *Server) stopConnector() {
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	if c != nil {
		// The successor inherits remembered entitlement gaps so a reconnect
		// does not re-probe them at warning level.
		memory := c.ExportMarketDataMemory()
		s.mu.Lock()
		s.marketDataMemory = memory
		s.mu.Unlock()
		s.persistEntitlementGaps(memory)
	}
	s.withConnectorEvidencePublication(c, nil, func() {
		s.connector = nil
		s.connectorEpoch++
	})
	if c == nil {
		return
	}
	if err := c.Stop(); err != nil {
		s.logger.Warnf("Connector.Stop: %v", err)
	}
	s.forgetOrderLifecycleJournal(c)
}

// gatewayConnector returns the live IBKR connector if one is constructed
// AND fully connected, or nil otherwise. All read handlers go through
// this — taking the snapshot under mu prevents the race where a handler
// reads s.connector as non-nil, stopConnector nils it, then the handler
// dereferences it for a method call.
//
// When the daemon is degraded (no connector, or connector not connected),
// this kicks off a background rediscover+reconnect via triggerReconnect.
// The current handler still returns ErrIBKRUnavailable to its caller —
// the next call to the daemon will see the result of the reconnect. This
// is what closes the AUTO-discovery hole where the daemon would stay
// pinned to a stale port after the user moved between Gateway and TWS.
func (s *Server) gatewayConnector() *ibkrlib.Connector {
	if s.opend != nil {
		return nil
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	// IsReady, not IsConnected: handlers also need to be armed. A connector
	// in {ready=false, conn=true} can't serve data — return nil so the
	// caller surfaces ErrIBKRUnavailable, while triggerReconnect rebuilds.
	if c == nil || !c.IsReady() || c.BackendLink().Down {
		s.triggerReconnect()
		return nil
	}
	return c
}

// brokerReads returns the read seam over the live IBKR connector, or nil
// exactly when gatewayConnector does: the same readiness rule and the same
// reconnect arming. Callers that store the result in an interface must test
// this pointer for nil first. One adapter is kept per connector and built on
// first use rather than at the publication site, because tests seat
// s.connector directly; a rebuilt connector gets a new adapter with the
// next generation, so a binding of the old one is never current on it.
func (s *Server) brokerReads() broker.Reads {
	if s.opend != nil {
		if !s.opend.Connector().IsReady() {
			return nil
		}
		return s.opend
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil
	}
	return s.adapterFor(c)
}

// brokerSession returns the session seam of the broker this daemon serves,
// ready or not, and never arms a reconnect: for a caller that only asks how
// the session stands. It is nil while no IBKR connector is published.
func (s *Server) brokerSession() broker.Session {
	if s.opend != nil {
		return s.opend
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	if c == nil {
		return nil
	}
	return s.adapterFor(c)
}

// sessionHealth is brokerSession's health, and whether a session is held.
func (s *Server) sessionHealth() (broker.SessionHealth, bool) {
	session := s.brokerSession()
	if session == nil {
		return broker.SessionHealth{}, false
	}
	return session.Health(), true
}

// adapterFor returns the adapter over c, building it when c is not the
// connector the current adapter wraps.
func (s *Server) adapterFor(c *ibkrlib.Connector) *brokerIBKR.Adapter {
	if c == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.brokerAdapter == nil || !s.brokerAdapter.Wraps(c) {
		s.brokerGeneration++
		var logf func(string, ...any)
		if s.logger != nil {
			logf = s.logger.Infof
		}
		s.brokerAdapter = brokerIBKR.New(c, s.brokerGeneration, logf)
	}
	return s.brokerAdapter
}

// sessionOf is the seam view of an adapter for the data-health recorder: a
// nil adapter is a nil Session, never an interface holding a nil pointer.
func sessionOf(a *brokerIBKR.Adapter) broker.Session {
	if a == nil {
		return nil
	}
	return a
}

func (s *Server) openSocket() error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	// We hold the instance flock; any peer holding the socket is by
	// definition stale (its lock would be released). Dial-probe first to
	// distinguish "stale file from a crashed predecessor" (safe to remove)
	// from "live peer that beat us to flock acquisition" (impossible, but
	// surface clearly if it ever happens).
	if fi, err := os.Stat(s.socketPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
		if c, err := net.DialTimeout("unix", s.socketPath, 200*time.Millisecond); err == nil {
			_ = c.Close()
			return fmt.Errorf("socket %s already serving despite holding lock; refusing to evict", s.socketPath)
		}
		if err := os.Remove(s.socketPath); err != nil {
			return fmt.Errorf("remove stale socket: %w", err)
		}
	}
	l, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix: %w", err)
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		return fmt.Errorf("chmod socket: %w", err)
	}
	s.listener = l
	return nil
}

// acceptLoop runs against a stable listener reference captured at Start
// time. Mutating s.listener (closeListener / Stop) only affects future
// Start calls; the live loop sees Accept return net.ErrClosed once that
// listener is closed and exits.
func (s *Server) acceptLoop(ctx context.Context, l net.Listener) {
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			s.logger.Warnf("accept: %v", err)
			continue
		}
		s.bumpActive(+1)
		go func() {
			defer s.bumpActive(-1)
			s.serveConn(ctx, conn)
		}()
	}
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	r := bufio.NewReaderSize(conn, 64<<10)
	enc := json.NewEncoder(conn)
	for {
		line, err := readBoundedLine(r, maxFrameBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) {
				return
			}
			if errors.Is(err, errFrameTooLarge) {
				// Frame too big to dispatch and we may be mid-frame
				// (no newline seen) — drop the connection after a
				// classified error so a buggy client gets a clear
				// signal instead of a silent close.
				_ = enc.Encode(rpc.Response{ID: "", Ok: false, Error: &rpc.Error{Code: rpc.CodeBadRequest, Message: err.Error()}})
				return
			}
			s.logger.Debugf("conn read: %v", err)
			return
		}
		var req rpc.Request
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpc.Response{ID: "", Ok: false, Error: &rpc.Error{Code: rpc.CodeBadRequest, Message: err.Error()}})
			continue
		}
		if req.Method == rpc.MethodDisplaySubscribe {
			s.handleDisplaySubscribe(connCtx, &req, conn, r)
			return
		}
		reqCtx, stop := connCtx, func() {}
		if cancelOnPeerCloseMethods[req.Method] {
			reqCtx, stop = cancelOnPeerClose(connCtx, conn, r)
		}
		terminal := s.dispatch(reqCtx, &req, enc, r)
		stop()
		if terminal {
			return
		}
	}
}

// readBoundedLine reads from r up to and including the next '\n', returning
// the line bytes including the trailing newline. Returns errFrameTooLarge
// if no newline appears within maxBytes — the caller should treat this as
// terminal and close the connection (mid-frame state is unrecoverable
// without an out-of-band resync token, which the protocol does not have).
//
// Uses bufio.ReadSlice in a loop so the per-iteration allocation stays
// bounded by bufio's internal buffer; the accumulated len(buf) check
// short-circuits before append can grow without bound.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			return nil, errFrameTooLarge
		}
		buf = append(buf, chunk...)
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// Got a partial chunk that filled bufio's internal buffer
			// without finding '\n'; keep reading.
			continue
		}
		return buf, err
	}
}

// recoverHandler is the defer target the dispatcher uses to convert a
// handler panic into an internal_error response on the *same* JSON-RPC id
// instead of letting it unwind through serveConn and kill the listener
// goroutine. The stack trace lands in the daemon log so the panic is
// debuggable; the misbehaving client gets a classified error and the
// other connected clients keep working.
func recoverHandler(logger *Logger, enc *json.Encoder, req *rpc.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	method := ""
	id := ""
	if req != nil {
		method = req.Method
		id = req.ID
	}
	logger.Errorf("panic in handler method=%s id=%s: %v\n%s", method, id, rec, debug.Stack())
	writeError(enc, id, rpc.CodeInternal, fmt.Sprintf("internal panic: %v", rec)+rpc.DefectHint)
}

func (s *Server) dispatch(ctx context.Context, req *rpc.Request, enc *json.Encoder, r *bufio.Reader) (terminal bool) {
	// A handler panic must not unwind through serveConn — that would kill
	// the per-connection goroutine and disconnect *other* clients sharing
	// the listener. Convert to a classified error on the request's id so
	// the panic is debuggable from the log and the misbehaving caller
	// gets a clean error.
	defer recoverHandler(s.logger, enc, req)
	// Per-request deadline. Streaming methods get no deadline (the stream
	// itself owns its lifetime). Unary handlers and adapters read the same RPC
	// timing entry, with each adapter adding explicit response headroom. That
	// lets the daemon return a classified timeout before its caller gives up.
	if _, ok := rpc.LookupMethodTiming(req.Method); !ok {
		writeError(enc, req.ID, rpc.CodeUnknownMethod, "unknown method: "+req.Method)
		return false
	}
	if s.notServedHere(req.Method) {
		writeError(enc, req.ID, rpc.CodeNotApplicable, ibkrOnlyMessage)
		return false
	}
	var cancel context.CancelFunc
	ctx, cancel = requestCtx(ctx, req.Method)
	defer cancel()
	if err := s.resolveRequestInstrument(ctx, req); err != nil {
		code, msg := classifyError(err)
		writeError(enc, req.ID, code, msg)
		return false
	}
	// A field the method's request does not have is refused, never dropped: a
	// misspelt or newer field would otherwise run the request without it. It
	// runs last, on the params the handler reads: a method this broker does not
	// serve says so first, and an instrument has been resolved or refused.
	if err := rpc.CheckParams(req.Method, req.Params); err != nil {
		writeError(enc, req.ID, rpc.CodeBadRequest, "decode params: "+err.Error())
		return false
	}
	switch req.Method {
	case rpc.MethodDisplaySubscribe:
		// serveConn handles this method with the owned socket and write deadlines.
		writeError(enc, req.ID, rpc.CodeInternal, "display stream requires its socket owner")
		return true
	case rpc.MethodQuoteSubscribe:
		s.handleQuoteSubscribe(ctx, req, enc, r)
		return true
	}
	route, ok := s.route(req.Method)
	if !ok {
		writeError(enc, req.ID, rpc.CodeUnknownMethod, "unknown method: "+req.Method)
		return false
	}
	s.unary(req, enc, func() (any, error) { return route.call(ctx, req) })
	return false
}

// requestCtx returns a derived context with the per-method unary
// deadline applied, plus its cancel func. Streaming methods (deadline
// == 0) pass parent through with a no-op cancel so callers can defer
// uniformly.
func requestCtx(parent context.Context, method string) (context.Context, context.CancelFunc) {
	if d := unaryDeadline(method); d > 0 {
		return context.WithTimeout(parent, d)
	}
	return parent, func() {}
}

// unaryDeadline reads the shared RPC timing authority. Adapters add their own
// explicit headroom to the same entry, so the daemon's classified timeout can
// cross the socket before the caller gives up. Streaming and unknown methods
// have no handler deadline; dispatch rejects unknown methods before this point.
func unaryDeadline(method string) time.Duration {
	timing, ok := rpc.LookupMethodTiming(method)
	if !ok || timing.Lifetime == rpc.MethodLifetimeStreaming {
		return 0
	}
	return timing.DaemonTimeout
}

// unary wraps a handler so result/error envelopes are uniform.
func (s *Server) unary(req *rpc.Request, enc *json.Encoder, fn func() (any, error)) {
	res, err := fn()
	if err != nil {
		code, msg := classifyError(err)
		writeError(enc, req.ID, code, msg)
		return
	}
	buf, err := json.Marshal(s.withInstrumentIDs(res))
	if err != nil {
		writeError(enc, req.ID, rpc.CodeInternal, "marshal result: "+err.Error()+rpc.DefectHint)
		return
	}
	_ = enc.Encode(rpc.Response{ID: req.ID, Ok: true, Result: buf})
}

func writeError(enc *json.Encoder, id, code, message string) {
	_ = enc.Encode(rpc.Response{ID: id, Ok: false, Error: &rpc.Error{Code: code, Message: message}})
}

func classifyError(err error) (string, string) {
	var bad *badRequestError
	var settingsConflict *rpc.Error
	var contractTimeout *chainContractTimeoutError
	var mdAbsent *ibkrlib.MarketDataAbsenceError
	var noQuoteRight *futu.QuoteRightError
	var regimeUnavailable *regimeSnapshotCacheUnavailableError
	switch {
	case rpc.IsDefect(err):
		// Canary's own fault: the message already ends with the hint.
		return rpc.CodeInternal, err.Error()
	case errors.As(err, &settingsConflict) && slices.Contains([]string{rpc.CodeSettingsConflict, rpc.CodeWatchlistConflict,
		rpc.CodePolicyInvalid, rpc.CodePolicyUnwritable, rpc.CodeConfirmationRequired, rpc.CodeRequestReused}, settingsConflict.Code):
		return settingsConflict.Code, settingsConflict.Message
	case errors.As(err, &regimeUnavailable):
		return rpc.CodeRegimeUnavailable, regimeUnavailable.Error()
	case errors.As(err, &bad):
		return rpc.CodeBadRequest, err.Error()
	case errors.As(err, &contractTimeout):
		return rpc.CodeTimeout, err.Error()
	case errors.As(err, &mdAbsent):
		// Entitlement-absence suppression (recent IBKR 354). Reuses the
		// symbol_inactive wire code — same caller semantics ("this symbol
		// will not produce data right now; do not hot-retry") — while the
		// message carries the precise rejection and retry time.
		return rpc.CodeSymbolInactive, err.Error()
	case errors.As(err, &noQuoteRight):
		// The same meaning as IBKR's entitlement absence; the words name the right.
		return rpc.CodeSymbolInactive, noQuoteRight.Error()
	case errors.Is(err, ibkrlib.ErrSymbolInactive):
		return rpc.CodeSymbolInactive, err.Error()
	case errors.Is(err, ibkrlib.ErrContractNoDefinition):
		// The broker answered that no such contract exists. Same caller
		// semantics as an inactive mark, and deliberately not the timeout
		// below: that branch used to absorb this case because the rejection
		// was invisible and the request ran out its budget instead.
		return rpc.CodeSymbolInactive, err.Error()
	case errors.Is(err, errIBKROnly):
		// Before the sentinel it also answers to: this broker does not serve the read.
		return rpc.CodeNotApplicable, err.Error()
	case errors.Is(err, ibkrlib.ErrIBKRUnavailable):
		return rpc.CodeGatewayUnavailable, err.Error()
	case errors.Is(err, futu.ErrNotConnected), errors.Is(err, futu.ErrSessionEnded), errors.Is(err, futu.ErrNoScope):
		// The session dropped between the daemon's check and the broker's read.
		return rpc.CodeGatewayUnavailable, fmt.Errorf("%w: %w", errOpenDUnavailable, err).Error()
	case errors.Is(err, errStagingRefused):
		return rpc.CodeOrderStagingRefused, err.Error()
	case errors.Is(err, ErrTradingDisabled):
		return rpc.CodeTradingDisabled, err.Error()
	case errors.Is(err, ibkrlib.ErrContractDetailsTimeout):
		return rpc.CodeTimeout, err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return rpc.CodeTimeout, err.Error()
	default:
		return rpc.CodeInternal, err.Error()
	}
}

func (s *Server) bumpActive(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeConns += delta
	s.resetIdleLocked()
}

func (s *Server) resetIdleLocked() {
	if s.idleTimer == nil {
		return
	}
	if s.activeConns > 0 {
		s.idleTimer.Stop()
		return
	}
	s.idleTimer.Reset(s.cfg.Daemon.IdleTimeout.Std())
}

func (s *Server) runIdleWatcher(ctx context.Context) {
	timeout := s.cfg.Daemon.IdleTimeout.Std()
	if timeout <= 0 {
		<-ctx.Done()
		return
	}
	s.mu.Lock()
	s.idleTimer = time.NewTimer(timeout)
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			s.idleTimer.Stop()
			return
		case <-s.idleStop:
			s.idleTimer.Stop()
			return
		case <-s.idleTimer.C:
			s.mu.Lock()
			active := s.activeConns
			s.mu.Unlock()
			if active == 0 && !s.isBusy() {
				s.logger.Infof("Idle timeout reached (%s); shutting down", timeout)
				return
			}
			s.mu.Lock()
			s.idleTimer.Reset(timeout)
			s.mu.Unlock()
		}
	}
}

// backgroundTasks returns the set of daemon-internal long-running
// work: computes that are running or waiting for a scheduled retry, and
// working orders that defer idle exit. Always returns a non-nil slice
// (possibly empty) so consumers can rely on len()==0 to mean idle.
//
// This is the single source of truth for "what background work is in
// flight." Three callers ride it: isBusy() (idle-watcher gate),
// handleStatusHealth (wire-emitted BackgroundTasks list), and the
// regime partial-envelope path (names the contending task in the
// ErrorMessage). Adding a new long-running task means adding one
// clause here; the three caller surfaces stay coherent automatically.
//
// Distinct from activeConns: those track open client sockets, but the
// engine-style background tasks run without any client connection held
// open. The breadth bootstrap can span multiple retry waits while
// IBKR's contract-details bucket refills, and gamma compute runs for
// minutes — both can outlive a CLI invocation that triggered them.
func (s *Server) backgroundTasks() []rpc.BackgroundTaskStatus {
	tasks := []rpc.BackgroundTaskStatus{}
	if s.marketTapeCollecting.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "market-tape", Status: "archiving"})
	}
	if s.chainRecorder.running.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "chain-recorder", Status: "recording"})
	}
	if s.breadth != nil && s.breadth.IsBusy() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "breadth-spx", Status: "computing"})
	}
	if s.zeroGamma != nil && s.zeroGamma.IsComputing() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "gamma-zero", Status: "computing"})
	}
	if s.regimePrewarming.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "regime-prewarm", Status: "computing"})
	}
	if s.regimeSnapshots != nil && s.regimeSnapshots.refreshing() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "regime-refresh", Status: "computing"})
	}
	if s.flexFetch.isBusy() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "flex-report", Status: "checking"})
	}
	if s.edgeBusy.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "canary-edge", Status: "backfilling"})
	}
	if s.scorecardBusy.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "canary-scorecard", Status: "scoring"})
	}
	if scoped, total, err := s.openBrokerOrderCounts(); err != nil && !errors.Is(err, ErrTradingDisabled) {
		// A configured journal that cannot be read is unknown order
		// authority, not zero: broker-side protective orders may still be
		// working, so idle exit stays deferred and the degradation is
		// visible in status instead of reading as a clean empty book. The
		// cost — a daemon that cannot idle-exit while its state directory
		// is broken — is the visible failure; going dark on fills would be
		// the silent one. A daemon with no order journal at all
		// (ErrTradingDisabled) has no broker-write capability to go dark
		// on and keeps its normal idle exit.
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "open-orders", Status: "journal unreadable; count unknown, idle exit deferred"})
	} else if err == nil && total > 0 {
		// A daemon that idle-exits while protective stops are working goes
		// dark on fills, cancels, and the order journal exactly when they
		// matter; stay up while any non-terminal order is on the books —
		// including other-scope rows. The status string leads with the
		// current-scope count so it agrees with the orders tab, and
		// discloses the off-scope remainder instead of silently differing.
		status := fmt.Sprintf("%d working", scoped)
		if rest := total - scoped; rest > 0 {
			status = fmt.Sprintf("%d working (+%d other scope)", scoped, rest)
		}
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "open-orders", Status: status})
	}
	return tasks
}

// openBrokerOrderCounts reports non-terminal journaled orders: scoped counts
// only the connected account/mode (what the orders tab shows), total spans
// all scopes (what idle shutdown must respect). A journal read error is
// returned as such — never flattened to zero counts.
func (s *Server) openBrokerOrderCounts() (scoped, total int, err error) {
	views, _, err := s.orderHealthSnapshot()
	if err != nil {
		return 0, 0, err
	}
	scope := s.currentBrokerStateScope()
	for _, v := range views {
		if !v.Open {
			continue
		}
		total++
		if orderViewMatchesBrokerScope(v, scope) {
			scoped++
		}
	}
	return scoped, total, nil
}

// isBusy reports whether the daemon has daemon-internal background work
// that should defer idle shutdown. Derived from backgroundTasks() so
// the idle watcher and the status surface never disagree about what's
// running.
func (s *Server) isBusy() bool {
	return len(s.backgroundTasks()) > 0
}
