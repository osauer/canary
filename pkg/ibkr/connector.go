// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v4/internal/logepisode"
	"github.com/osauer/canary/v4/pkg/ibkr/internal/logging"
)

var connectorLogger = logging.Component("IBKR Connector")
var marketDataLogger = logging.Component("IBKR MarketData")

// OptionSubscriptionGenericTicks requests option volume, OI, IV, and history.
const OptionSubscriptionGenericTicks = "100,101,104,106"

// OptionOpenInterestGenericTick requests call and put open interest.
const OptionOpenInterestGenericTick = "101"

const (
	// OptionModelDataTypeLive identifies live/frozen model tick 13.
	OptionModelDataTypeLive = 1
	// OptionModelDataTypeDelayed identifies delayed model tick 83.
	OptionModelDataTypeDelayed = 3
)

// ErrSymbolInactive indicates IBKR has reported the contract is unavailable (e.g., delisted).
var ErrSymbolInactive = errors.New("symbol marked inactive")

// ErrContractDetailsTimeout indicates contract details did not arrive in time.
var ErrContractDetailsTimeout = errors.New("timeout waiting for contract details")

// ErrContractNoDefinition is IBKR's definitive missing-contract verdict.
var ErrContractNoDefinition = errors.New("no security definition for contract")

// ErrBrokerIDNamespaceConflict reports that an explicit broker order/WhatIf
// ID is still owned by an open read-only request. The broker-adjacent
// operation is refused before local indexing or wire send and may be retried.
var ErrBrokerIDNamespaceConflict = errors.New("broker id namespace conflict")

// Connector owns one broker connection and its in-memory subscriptions and caches.
type Connector struct {
	// marketRules caches price rules by broker session and rule ID.
	marketRulesMu sync.Mutex
	marketRules   map[marketRuleKey][]PriceIncrement

	// symbolSearch serialises and paces listing searches.
	symbolSearch symbolSearchPacing

	// A failed cancellation retains the read subscription until the session
	// changes; repeated refreshes must not accumulate live broker streams.
	positionsRefreshMu          sync.Mutex
	positionsRefreshUncancelled ConnectorSessionBinding

	display displayChanges
	name    string
	config  *ConnectorConfig
	conn    *Connection

	fetchContractDetails func(string, time.Duration) ([]ContractDetailsLite, error)
	contractTimingHook   func(string, time.Duration, bool)
	// briefQuoteOpenHook, a test seam, runs after AcquireBriefQuote found no
	// line and before it opens one.
	briefQuoteOpenHook      func()
	resolveWSHContract      func(context.Context, string, time.Duration) (*ContractDetailsLite, error)
	resolveWSHExactContract func(context.Context, string, int, time.Duration) (*ContractDetailsLite, error)
	wshNow                  func() time.Time
	wshGateMu               sync.Mutex
	wshGate                 chan struct{}
	wshMetadataConn         *Connection
	wshMetadataReadyAt      time.Time
	wshEarningsEventTag     string

	// Component state
	running   bool
	lastError error
	mu        sync.RWMutex
	ready     bool // true after handlers registered and startup completes

	// Market data subscriptions
	subscriptions map[string]*Subscription
	reqIDMap      map[int]string // Maps request IDs to symbols or routed subscription keys
	subMu         sync.RWMutex
	exactQuoteSeq atomic.Uint64
	optionPending map[string]*optionSubscriptionFlight // protected by subMu

	// Order management
	openOrders       map[string]*trackedOrder
	brokerOrderIndex map[string]string // IB order ID -> internal order ID
	// placedOrderIDs are the broker order IDs this Connector placed as new
	// orders (PlacedOrderID); an ID it only changed is not among them.
	placedOrderIDs map[int]struct{}
	// orderIDHighWater is the bounded monotonic broker-ID reservation frontier.
	orderIDHighWater int
	// stagedOrderIDs are the orders this Connector sent untransmitted. They
	// are in no broker report while they wait, so a broker error for one is
	// delivered on this set alone. Guarded by orderMu.
	stagedOrderIDs   map[int]struct{}
	orderMu          sync.RWMutex
	orderLifecycleMu sync.RWMutex
	orderLifecycle   []orderLifecycleHandlerEntry
	// handlerRegistration guards the one-time base-handler installation on a
	// concrete Connection. Installation happens before Connect starts the wire
	// reader, so lifecycle frames never need a lossy/reordering startup queue.
	handlerRegistrationMu sync.Mutex
	handlerRegistrations  map[*Connection]struct{}
	// orderLifecycleGeneration advances for every non-WhatIf order lifecycle
	// callback accepted by this Connector. Inventory captures compare this value
	// so an intervening lifecycle receipt cannot authorize a false negative.
	orderLifecycleGeneration atomic.Uint64
	// evidenceBarrier linearizes socket/order receipts with structural reads.
	evidenceBarrier sync.RWMutex
	// publicationBarrier linearizes daemon connector publication against the
	// final transport section of a protected broker operation. It is separate
	// from evidenceBarrier and its read side is acquired only after pacing and
	// transport admission, so a paused sender cannot deadlock unpublication.
	publicationBarrier sync.RWMutex
	// brokerIDNamespaceMu serializes FEE ownership with the shared broker-ID
	// frontier; Connection.reqIDMu remains the allocation authority.
	brokerIDNamespaceMu sync.Mutex
	// whatIfBeforeBrokerIDClaim is a deterministic rollover seam. Production
	// leaves it nil; tests pause before the broker-ID claim.
	whatIfBeforeBrokerIDClaim func()

	// Open-order snapshot plumbing is an epoch-bound single-flight because
	// reqAllOpenOrders has no request ID, so timed-out flights remain poisoned.
	requestAllOpenOrders       func() error // test seam; nil uses the bound Connection
	openOrderSnapshotMu        sync.Mutex
	openOrderSnapshot          *openOrderSnapshotFlight
	openOrderSnapshotPoison    openOrderSnapshotBinding
	openOrderSnapshotPoisonAt  time.Time
	openOrderSnapshotPoisonErr error
	// openOrderSnapshotDone is the session of the last complete snapshot.
	openOrderSnapshotDone       openOrderSnapshotBinding
	openOrderSnapshotDoneAt     time.Time
	openOrderSnapshotTimeout    time.Duration
	openOrderSnapshotBeforeSend func()

	// executions are the in-flight reqExecutions answers keyed by request ID;
	// execDetails that carry one of these IDs are a requested inventory, not a
	// live fill, and are routed here instead of to the lifecycle handlers.
	executionsMu sync.Mutex
	executions   map[int]*executionsFlight
	// executionsExpired holds the request IDs whose flight ended without its
	// execDetailsEnd, with the time it ended, so a late end is told apart
	// from a message nobody asked for.
	executionsExpired map[int]time.Time

	// orderStatusLogSig dedupes the high-frequency order-status log line.
	// IBKR re-sends unchanged orderStatus frames many times per second. Keep one
	// signature per broker order ID and demote verbatim repeats to debug so
	// INFO carries only genuine transitions. Purely a logging concern —
	// the log path never widens the orderMu critical section.
	orderStatusLogMu  sync.Mutex
	orderStatusLogSig map[string]string

	// Lightweight contract details cache to improve routing during OOH sessions
	contractMu         sync.RWMutex
	contractCache      map[string]ContractDetailsLite
	retiredContracts   map[string]int       // symbol -> conID IBKR rejected; guarded by contractMu
	listingRoutes      map[int]listingRoute // by conID; guarded by contractMu
	inactiveMu         sync.RWMutex
	inactiveSymbols    map[string]inactiveSymbolState
	inactiveCandidates map[string]inactiveCandidateState
	// reviewedTerminal is the caller-owned set of stocks with reviewed
	// terminal evidence (see SetReviewedTerminal). Unlike inactiveSymbols it
	// survives connection loss and carries its reviewed evidence deadline.
	reviewedTerminal map[string]ReviewedTerminalStock
	// contractDetailsFlights coalesces identical unresolved contract requests.
	// The broker sees one reqContractDetails and concurrent callers whose wait
	// budgets remain open see the same terminal result; exact identities stay separate.
	contractDetailsFlightMu sync.Mutex
	contractDetailsFlights  map[string]*contractDetailsFlight
	// frontFutures retains completed identities only within a broker session.
	// It also owns bounded acquisition when an individual caller stops waiting.
	frontFutureMu     sync.Mutex
	frontFutures      map[string]*frontFutureResolution
	frontFutureActive int
	// contractWarningState bounds repeated unresolved-contract warning lines.
	contractWarningMu    sync.Mutex
	contractWarningState map[string]contractWarningState
	contractWarningNow   func() time.Time

	// mktDataAbsent remembers terminal rejections without persisting entitlements.
	absenceMu     sync.Mutex
	mktDataAbsent map[string]marketDataAbsence
	absenceNow    func() time.Time
	// entitlementGapWarned records, per instrument (entitlementGapNoticeKey),
	// when a terminal 354 first warned; repeats inside entitlementGapMemory
	// log at INFO.
	// Guarded by absenceMu.
	entitlementGapWarned map[string]time.Time
	// contractMisses rate-bounds re-resolution of symbols the broker answered
	// "no security definition" for. Unlike inactiveSymbols this is not a
	// verdict — only an escalating probe backoff — so it stays effective while
	// a data-farm impairment vetoes inactive marking (the state in which an
	// unresolvable held symbol was observed retrying at full poll rate).
	contractMissMu  sync.Mutex
	contractMisses  map[string]contractResolutionMiss
	contractMissNow func() time.Time
	// marketDataModeMu serializes connection-global reqMarketDataType changes.
	marketDataModeMu sync.Mutex

	// acctUpdatesMu guards the account-updates resubscribe throttle (see
	// maybeResubscribeAccountUpdates) and the stream's current account.
	acctUpdatesMu      sync.Mutex
	acctUpdatesLastAt  time.Time
	acctUpdatesAccount string
	acctUpdatesHeld    portfolioHeldEpisode
	acctUpdatesNow     func() time.Time

	// pnlResubMu guards the daily-P&L resubscribe throttle.
	pnlRepairMu    sync.Mutex
	pnlResubMu     sync.Mutex
	pnlResubLastAt time.Time
	pnlResubNow    func() time.Time
	pnlSilenceLog  logepisode.State

	// backendConnMu guards backend-link health; a disconnected backend cannot
	// carry a locally accepted broker operation. The counters make chronic
	// link flapping (dozens of loss/restore cycles a night) one first-class
	// status observation instead of a scattering of repeated warnings, and
	// the episode state coalesces the log to one disturbance per summary —
	// see backend_link.go.
	backendConnMu             sync.Mutex
	backendConnDown           bool
	backendConnAt             time.Time
	backendConnLosses         int
	backendConnLossesInWindow int
	backendConnLastOutage     time.Duration
	backendConnLongestOutage  time.Duration
	maintWindows              []MaintenanceWindow
	backendSessionOpen        func(time.Time) bool
	backendLogRequired        func(time.Time, time.Time) bool
	backendLossWarned         bool
	backendEpisodeWarned      bool
	epActive                  bool
	epStart                   time.Time
	epLastRestore             time.Time
	epLosses                  int
	epLossesInWindow          int
	epLongest                 time.Duration
	epTimer                   *time.Timer
	// epGen invalidates an already-fired finalize timer that lost the mutex
	// race against a new loss extending the episode.
	epGen int
	epGap time.Duration // test override; 0 means backendEpisodeGap
	// mdReplayInFlight collapses concurrent code-1101 subscription replays.
	mdReplayInFlight atomic.Bool

	// Option IV tracking (by underlying symbol or per-contract key)
	optMu           sync.RWMutex
	optIV           map[string]float64 // last observed implied vol (fraction, e.g., 0.30)
	optIVDataType   map[string]int     // model-tick source: 1=tick 13, 3=tick 83; absent for generic tick 24
	optReqIDs       map[int]string     // option reqID -> underlying or option market-data key
	optQuoteBid     map[string]float64 // last observed option bid per underlying
	optQuoteAsk     map[string]float64 // last observed option ask per underlying
	optPrevClose    map[string]float64 // tick 9 on the option contract itself (NOT the underlying)
	optGreeks       map[string]Greeks  // last observed model-computation greeks per option key
	optGreeksSeen   map[string]GreekComponents
	optUnderlyingPx map[string]float64 // model-computation underlying price per option key

	// In-flight reqContractDetails requests keyed by reqID let terminal notices
	// fail the pending wait. Without them a code 200 answering one burned the
	// caller's whole budget and reported a timeout (disguising the broker's
	// definitive answer as a transient) and never reached inactive marking.
	contractDetailsMu   sync.Mutex
	contractDetailsReqs map[int]*contractDetailsRequest

	// Historical data requests (HMDS)
	historicalMu           sync.Mutex
	historicalReqs         map[int]*historicalRequest
	historicalBackoff      map[string]int
	historicalExactFlights map[string]*historicalExactFlight
	historicalRouteReqs    map[int]chan error
	historicalNow          func() time.Time

	// dataFarms records the latest notice per farm; status exposes unhealthy rows.
	dataFarmMu     sync.RWMutex
	dataFarms      map[string]DataFarmStatus
	farmRecoveryAt time.Time
	// farmLog dedupes farm transition lines with the daemon's other lanes.
	farmLog atomic.Pointer[FarmTransitionLog]

	// historicalStall notices a Gateway that holds history requests unanswered.
	historicalStall historicalStall
	// answers keeps the answer and timeout clocks behind AnswerPath.
	answers answerClock

	// pnl owns account and per-contract P&L subscriptions and is never nil.
	pnl *pnlCache
}

// ConnectorConfig configures the single [Connection] owned by a [Connector].
// A nil BaseConfig uses [DefaultConfig]. PreferredClientID falls back first to
// BaseConfig.ClientID and then to 1. [NewConnector] copies both config values.
type ConnectorConfig struct {
	// Deprecated: ServiceName is retained for v2 source compatibility and has no effect.
	ServiceName       string
	PreferredClientID int
	BaseConfig        *ConnectionConfig
	// OpenOrderSnapshotTimeout bounds the wait for an open-order snapshot's
	// openOrderEnd before the socket generation is poisoned; zero uses 15 s.
	OpenOrderSnapshotTimeout time.Duration
}

// MarketDataAbsences snapshots every route key whose terminal entitlement
// rejection is still inside its retry window, ordered by key. Expired records
// are dropped on read exactly as marketDataAbsenceFor drops them, so an
// observation surface can never name a key the subscribe paths would already
// let through. A shared quote line that a 354 moved to the delayed feed is
// named for the same window even when a farm-impairment veto withheld the
// suppressing record, but only once it serves a delayed price: the vetoed 354
// is no entitlement verdict, so the entry discloses the served mode rather
// than a refusal or a gate. Message stays untrusted broker text; callers that
// classify must read Code.
func (c *Connector) MarketDataAbsences() []MarketDataAbsenceError {
	if c == nil {
		return nil
	}
	now := c.absenceClock()
	c.absenceMu.Lock()
	out := make([]MarketDataAbsenceError, 0, len(c.mktDataAbsent))
	recorded := make(map[string]bool, len(c.mktDataAbsent))
	for key, entry := range c.mktDataAbsent {
		if now.Sub(entry.at) >= marketDataAbsenceRetry {
			delete(c.mktDataAbsent, key)
			continue
		}
		recorded[key] = true
		out = append(out, marketDataAbsenceReport(key, entry))
	}
	c.absenceMu.Unlock()
	c.subMu.RLock()
	for i := range out {
		out[i].FallbackDataType, out[i].FallbackReceivedAt = c.servedDelayedQuote(c.subscriptions[out[i].Key])
	}
	for key, sub := range c.subscriptions {
		if sub == nil || sub.fallbackRefusal == nil || recorded[key] || now.Sub(sub.fallbackRefusal.at) >= marketDataAbsenceRetry {
			continue
		}
		report := marketDataAbsenceReport(key, *sub.fallbackRefusal)
		report.FallbackDataType, report.FallbackReceivedAt = c.servedDelayedQuote(sub)
		if report.FallbackDataType != 0 {
			out = append(out, report)
		}
	}
	c.subMu.RUnlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// ConnectorSessionBinding is an opaque, process-local identity for the
// Connector's current Connection object and socket generation. Callers may
// retain it and ask the originating Connector whether it is still current,
// but cannot manufacture broker authority from its contents.
type ConnectorSessionBinding struct {
	connector  *Connector
	connection *Connection
	epoch      uint64
}

// HistoricalSessionBinding preserves the historical-data API name while all
// broker-adjacent cached receipts share the same socket-session identity.
type HistoricalSessionBinding = ConnectorSessionBinding

// NewConnector constructs a stopped Connector for one broker connection.
func NewConnector(config *ConnectorConfig) *Connector {
	if config == nil {
		config = &ConnectorConfig{}
	} else {
		configCopy := *config
		config = &configCopy
	}
	if config.BaseConfig == nil {
		config.BaseConfig = DefaultConfig()
	} else {
		baseConfigCopy := *config.BaseConfig
		config.BaseConfig = &baseConfigCopy
	}
	if config.PreferredClientID == 0 {
		config.PreferredClientID = config.BaseConfig.ClientID
	}
	if config.PreferredClientID == 0 {
		config.PreferredClientID = 1
	}

	// Honour IBKR_PACKET_LOG_TEMPLATE if set and BaseConfig didn't already pin
	// a packet log path. Template tokens: trailing path-separator means
	// "treat as directory"; otherwise the "%d" placeholder gets the client ID,
	// and a template without one gets "_%d.log" appended.
	// docgen:env IBKR_PACKET_LOG_TEMPLATE | Template path for raw IBKR wire-packet logs. Trailing `/` treats as directory; `%d` placeholder gets the gateway client ID. Unset disables wire logging.
	if template := strings.TrimSpace(os.Getenv("IBKR_PACKET_LOG_TEMPLATE")); template != "" && config.BaseConfig.PacketLogPath == "" {
		if strings.HasSuffix(template, string(os.PathSeparator)) {
			template = filepath.Join(template, "ibkr_client_%d.log")
		} else if !strings.Contains(template, "%d") {
			template = template + "_%d.log"
		}
		config.BaseConfig.PacketLogPath = fmt.Sprintf(template, config.PreferredClientID)
	}

	connCfg := *config.BaseConfig
	connCfg.ClientID = config.PreferredClientID

	c := &Connector{
		name:                   "IBKRConnector",
		config:                 config,
		conn:                   NewConnection(&connCfg),
		subscriptions:          make(map[string]*Subscription),
		reqIDMap:               make(map[int]string),
		openOrders:             make(map[string]*trackedOrder),
		brokerOrderIndex:       make(map[string]string),
		orderStatusLogSig:      make(map[string]string),
		contractCache:          make(map[string]ContractDetailsLite),
		contractDetailsFlights: make(map[string]*contractDetailsFlight),
		contractWarningState:   make(map[string]contractWarningState),
		optIV:                  make(map[string]float64),
		optIVDataType:          make(map[string]int),
		optReqIDs:              make(map[int]string),
		optQuoteBid:            make(map[string]float64),
		optQuoteAsk:            make(map[string]float64),
		optPrevClose:           make(map[string]float64),
		optGreeks:              make(map[string]Greeks),
		optGreeksSeen:          make(map[string]GreekComponents),
		optUnderlyingPx:        make(map[string]float64),
		contractDetailsReqs:    make(map[int]*contractDetailsRequest),
		historicalReqs:         make(map[int]*historicalRequest),
		historicalBackoff:      make(map[string]int),
		historicalExactFlights: make(map[string]*historicalExactFlight),
		historicalRouteReqs:    make(map[int]chan error),
		pnl:                    newPnLCache(),
	}
	c.openOrderSnapshotTimeout = config.OpenOrderSnapshotTimeout
	c.conn.evidenceBarrier = &c.evidenceBarrier
	c.conn.publicationBarrier = &c.publicationBarrier
	c.conn.displayChanged = c.display.notify
	c.fetchContractDetails = c.FetchContractDetails
	c.resolveWSHContract = c.resolveWSHStockContract
	c.resolveWSHExactContract = c.resolveWSHExactStockContract
	c.wshGate = make(chan struct{}, 1)
	c.wshGate <- struct{}{}
	return c
}

func (c *Connector) logInfo(format string, args ...any) {
	connectorLogger.Infof("%s: "+format, append([]any{c.name}, args...)...)
}

func (c *Connector) logWarn(format string, args ...any) {
	connectorLogger.Warnf("%s: "+format, append([]any{c.name}, args...)...)
}

func (c *Connector) logDebug(format string, args ...any) {
	connectorLogger.Debugf("%s: "+format, append([]any{c.name}, args...)...)
}

func (c *Connector) recordContractTiming(symbol string, elapsed time.Duration, resolved bool) {
	if symbol == "" || elapsed <= 0 {
		return
	}
	if c.contractTimingHook != nil {
		c.contractTimingHook(symbol, elapsed, resolved)
	}
	if c.conn != nil {
		c.conn.observeContractTiming(symbol, elapsed, resolved)
	}
}

// Start attaches lifecycle handlers and attempts to open the Connector's
// broker connection. It returns an error when already started. An initial
// connection failure leaves the Connector running but not ready and is exposed
// through [Connector.LastError], so that failure does not make Start fail.
// Context cancellation bounds the connection attempt.
func (c *Connector) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return fmt.Errorf("connector already running")
	}
	c.mu.Unlock()

	// Connector start/stop narration and the degraded-connect lines log at
	// Debug: the daemon rebuilds the connector on every reconnect cycle while
	// the gateway is down, so at INFO/WARN this floods ibkr-daemon.log
	// (~4k×/night off-hours). A *successful* start still logs "started
	// successfully" at INFO below. The degraded-connect WARN is demoted too:
	// it fires 1:1 with the daemon's gateway-unreachable verdict (which is
	// deduped to one WARN per outage), and programmatic callers read the
	// failure via LastError() rather than this log line.
	c.logDebug("Starting IBKR connector (client_id: %d)", c.config.PreferredClientID)

	c.attachConnectionHooks(c.conn)

	if err := c.conn.Connect(ctx); err != nil {
		c.logDebug("Failed to connect to IBKR: %v", err)
		c.logDebug("Running in degraded mode without IBKR connection")
		c.mu.Lock()
		c.running = true
		c.lastError = err
		c.mu.Unlock()
		return nil
	}

	c.mu.Lock()
	c.running = true
	c.lastError = nil
	c.mu.Unlock()

	c.logInfo("IBKR connector started successfully (client_id: %d)", c.config.PreferredClientID)

	return nil
}

// LastError returns the most recent connector startup error that left the
// connector in degraded mode. Empty means either healthy or no concrete
// connector-level diagnosis is available.
func (c *Connector) LastError() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastError == nil {
		return ""
	}
	return c.lastError.Error()
}

// SessionStartFailure reports why the latest connect attempt's API session
// did not start after the Gateway accepted the socket and answered the
// version handshake, and how many messages the Gateway sent after START_API.
// It is readable while Start is still retrying, and nil before such a
// failure and once a session starts.
func (c *Connector) SessionStartFailure() (messages int, err error) {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	return conn.SessionStartFailure()
}

// LastConnectError returns the error behind LastError with its wrapping
// intact, so a caller can classify it — for example with errors.Is against
// ErrRejectedBeforeHandshake. It is nil when the connector is healthy or
// has no connector-level diagnosis.
func (c *Connector) LastConnectError() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastError
}

func (c *Connector) attachConnectionHooks(conn *Connection) {
	c.ensureHandlersRegistered(conn)
	conn.SetOnConnect(func() {
		c.onConnectionEstablished(conn)
	})
	conn.SetOnDisconnect(func(err error) {
		c.onConnectionLost(conn)
	})

	// If the connection is already established (e.g., reused after a hot
	// reconfigure), publish it ready immediately. The handlers were installed
	// above before this publication.
	if conn.IsConnected() {
		c.onConnectionEstablished(conn)
	}
}

func (c *Connector) onConnectionEstablished(conn *Connection) {
	defer c.display.notify()
	c.resetWSHMetadataReadiness()
	c.evidenceBarrier.RLock()
	c.invalidateUnstampedConnectorObservations(conn)
	c.mu.Lock()
	c.conn = conn
	c.ready = true
	c.lastError = nil
	c.mu.Unlock()
	c.evidenceBarrier.RUnlock()
}

func (c *Connector) onConnectionLost(conn *Connection) {
	defer c.display.notify()
	c.resetWSHMetadataReadiness()
	c.evidenceBarrier.RLock()
	c.mu.Lock()
	if c.conn == conn {
		c.ready = false
	}
	c.mu.Unlock()
	c.invalidateUnstampedConnectorObservations(conn)
	c.evidenceBarrier.RUnlock()
	c.endSessionHistory(conn)
	// Keep every epoch-aware inbound hook on the retired Connection. Stop has
	// a bounded drain, so a decoded late frame must still reach exact-session
	// rejection (and order-lifecycle uncertainty) instead of being dropped.
	// Forget the PnL reqIDs — they belong to a now-dead Connection. The
	// daemon's post-connect setup callback re-subscribes once the next
	// handshake completes; per-position subscriptions resume lazily on
	// the next positions call.
	if c.pnl != nil {
		c.pnl.mu.Lock()
		c.pnl.accountReqID = 0
		c.pnl.accountAcct = ""
		c.pnl.accountStartedAt = time.Time{}
		c.pnl.account = AccountDailyPnL{}
		c.pnl.positionReqIDs = make(map[int]int)
		c.pnl.positionByReqID = make(map[int]int)
		c.pnl.positionSnapshot = make(map[int]PositionDailyPnL)
		c.pnl.mu.Unlock()
	}
}

// invalidateUnstampedConnectorObservations drops in-memory broker facts whose
// public identity does not carry a socket epoch. It intentionally retains the
// order lifecycle/journal correlation maps so late retired-session receipts
// can still latch uncertainty; market, contract, farm, entitlement, and
// account-derived caches must be repopulated by the successor session.
func (c *Connector) invalidateUnstampedConnectorObservations(conn *Connection) {
	if c == nil || conn == nil {
		return
	}
	c.mu.RLock()
	owned := c.conn == conn
	c.mu.RUnlock()
	if !owned {
		return
	}
	c.subMu.Lock()
	for _, sub := range c.subscriptions {
		if sub.liveRetryTimer != nil {
			sub.liveRetryTimer.Stop()
		}
	}
	clear(c.subscriptions)
	clear(c.reqIDMap)
	c.subMu.Unlock()
	c.backendConnMu.Lock()
	c.backendConnDown = false
	c.backendConnAt = time.Time{}
	c.backendConnMu.Unlock()
	c.contractMu.Lock()
	clear(c.contractCache)
	c.contractMu.Unlock()
	// reviewedTerminal is caller-owned evidence, not a session observation,
	// so it deliberately survives here.
	c.inactiveMu.Lock()
	clear(c.inactiveSymbols)
	clear(c.inactiveCandidates)
	c.inactiveMu.Unlock()
	c.absenceMu.Lock()
	clear(c.mktDataAbsent)
	c.absenceMu.Unlock()
	c.optMu.Lock()
	clear(c.optIV)
	clear(c.optIVDataType)
	clear(c.optReqIDs)
	clear(c.optQuoteBid)
	clear(c.optQuoteAsk)
	clear(c.optPrevClose)
	clear(c.optGreeks)
	clear(c.optGreeksSeen)
	clear(c.optUnderlyingPx)
	c.optMu.Unlock()
	c.dataFarmMu.Lock()
	clear(c.dataFarms)
	c.dataFarmMu.Unlock()
	c.acctUpdatesMu.Lock()
	c.acctUpdatesLastAt = time.Time{}
	c.acctUpdatesAccount = ""
	c.acctUpdatesHeld = portfolioHeldEpisode{}
	c.acctUpdatesMu.Unlock()
	c.pnlResubMu.Lock()
	c.pnlResubLastAt = time.Time{}
	c.pnlResubMu.Unlock()
}

func (c *Connector) ensureHandlersRegistered(conn *Connection) {
	if c == nil || conn == nil {
		return
	}
	c.handlerRegistrationMu.Lock()
	if c.handlerRegistrations == nil {
		c.handlerRegistrations = make(map[*Connection]struct{})
	}
	if _, ok := c.handlerRegistrations[conn]; ok {
		c.handlerRegistrationMu.Unlock()
		return
	}
	// Keep the install mutex through the full fixed handler set. A concurrent
	// attach must not observe the Connection as registered and start its reader
	// while only a prefix of lifecycle handlers exists.
	c.handlerRegistrations[conn] = struct{}{}
	c.registerHandlers(conn)
	c.handlerRegistrationMu.Unlock()
}

// Stop marks the Connector stopped, cancels its P&L subscriptions, and closes
// the broker connection. It is idempotent. The Connector remains a valid value
// after Stop; later method calls report unavailable state or no-op as defined by
// each method.
func (c *Connector) Stop() error {
	// Drop c.mu BEFORE calling into conn.Disconnect — that path fires the
	// registered onDisconnect callback (attachConnectionHooks.func2), which
	// calls back into onConnectionLost and tries to acquire c.mu. Holding
	// mu across the callback would deadlock the shutdown path, hanging the
	// daemon process after idle timeout / SIGTERM.
	//
	// Marking running=false before releasing the lock is the right boundary:
	// any reentrant caller that re-checks c.running mid-shutdown sees a
	// stopped connector and no-ops.
	c.mu.Lock()
	if !c.running {
		c.mu.Unlock()
		return nil
	}
	conn := c.conn
	c.running = false
	c.mu.Unlock()

	// Debug, not Info: the daemon calls Stop on every reconnect-cycle teardown
	// while the gateway is down (see the demotion note in Start).
	c.logDebug("Stopping IBKR connector")

	c.stopBackendEpisodeTimer()

	// Cancel any live PnL subscriptions before the connection drops.
	// Best-effort: the gateway drops subscriptions on socket close anyway,
	// but explicit cancels keep the gateway-side reqID slot count tidy
	// across daemon restarts.
	c.cancelAllPnL()

	if conn != nil {
		if err := conn.Disconnect(); err != nil {
			c.logWarn("Error disconnecting: %v", err)
		}
	}

	c.logDebug("IBKR connector stopped")

	return nil
}

// PortfolioProjectionGeneration returns the current structural portfolio
// frontier without issuing a broker request. It advances for scope,
// completeness, contract-set, or quantity changes, but not mark/PnL-only
// updates.
func (c *Connector) PortfolioProjectionGeneration() uint64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return 0
	}
	return conn.PortfolioProjectionGeneration()
}

// PortfolioProjectionBinding is a caller-owned, exact-session snapshot of the
// structural portfolio projection and its typed stream receipt.
type PortfolioProjectionBinding struct {
	Session    ConnectorSessionBinding
	Positions  []*RawPosition
	Health     PortfolioStreamHealth
	Generation uint64
}

// CapturePortfolioProjectionForSession snapshots positions, health, and the
// structural generation while portfolio/session mutations are excluded.
// False means binding is stale or the Connector is not ready.
func (c *Connector) CapturePortfolioProjectionForSession(binding ConnectorSessionBinding) (PortfolioProjectionBinding, bool) {
	if c == nil {
		return PortfolioProjectionBinding{}, false
	}
	c.publicationBarrier.RLock()
	defer c.publicationBarrier.RUnlock()
	c.evidenceBarrier.Lock()
	defer c.evidenceBarrier.Unlock()
	if !c.SessionCurrent(binding) {
		return PortfolioProjectionBinding{}, false
	}
	positions, health := binding.connection.GetPositionsWithPortfolioHealth()
	return PortfolioProjectionBinding{
		Session: binding, Positions: c.filteredCachedPositions(positions),
		Health: health, Generation: health.ProjectionGeneration,
	}, true
}

// lockInboundCapture holds the publication read side, conn's inbound lease
// exclusively and the evidence write side, for a capture that must see one
// inbound generation. It never holds the inbound lease while it waits for
// evidence: every inbound frame, ticks included, needs that lease, and
// evidence stays held for as long as a derived-state commit takes, so a
// capture queued for evidence behind the lease stopped the reader for that
// long. Whichever of the two it waits for, it only tries the other, and a try
// never waits, so it cannot invert the canonical order (publication,
// inbound, evidence) against a reader that holds the lease and wants
// evidence. It queues for evidence first; when the reader is inside a frame
// it lets evidence go, waits for the frame to finish, and tries evidence.
// After inboundCaptureAttempts it takes the canonical order, which is always
// live.
func (c *Connector) lockInboundCapture(conn *Connection) (unlock func()) {
	unlock = func() {
		c.evidenceBarrier.Unlock()
		conn.inboundEpochMu.Unlock()
		c.publicationBarrier.RUnlock()
	}
	for range inboundCaptureAttempts {
		c.publicationBarrier.RLock()
		c.evidenceBarrier.Lock()
		if conn.inboundEpochMu.TryLock() {
			return unlock
		}
		c.evidenceBarrier.Unlock()
		conn.inboundEpochMu.Lock()
		if c.evidenceBarrier.TryLock() {
			return unlock
		}
		conn.inboundEpochMu.Unlock()
		c.publicationBarrier.RUnlock()
	}
	c.publicationBarrier.RLock()
	conn.inboundEpochMu.Lock()
	c.evidenceBarrier.Lock()
	return unlock
}

// inboundCaptureAttempts bounds lockInboundCapture's tries before it falls
// back to the canonical order. A try fails while the reader is inside a
// frame or another holder has the lock the capture did not wait for.
const inboundCaptureAttempts = 4

// CapturePortfolioProjectionForBoundSession snapshots the structural
// portfolio authority without acquiring publicationBarrier or evidenceBarrier.
// It is only valid from a protected order wire guard while the transport owns
// publicationBarrier for reading and evidenceBarrier exclusively. Keeping this
// variant lock-free preserves the publication-then-evidence lock order.
func (c *Connector) CapturePortfolioProjectionForBoundSession(binding ConnectorSessionBinding) (PortfolioProjectionBinding, bool) {
	if c == nil || !c.SessionCurrent(binding) {
		return PortfolioProjectionBinding{}, false
	}
	positions, health := binding.connection.GetPositionsWithPortfolioHealth()
	if !c.SessionCurrent(binding) {
		return PortfolioProjectionBinding{}, false
	}
	return PortfolioProjectionBinding{
		Session: binding, Positions: c.filteredCachedPositions(positions),
		Health: health, Generation: health.ProjectionGeneration,
	}, true
}

// BrokerEvidenceBinding is a point-in-time identity for the Connector session,
// order callback frontier, and structural portfolio projection.
type BrokerEvidenceBinding struct {
	Session                       ConnectorSessionBinding
	OrderLifecycleGeneration      uint64
	PortfolioProjectionGeneration uint64
}

// CaptureBrokerEvidence returns one stable broker-evidence frontier. False
// means the Connector is not a ready current session.
func (c *Connector) CaptureBrokerEvidence() (BrokerEvidenceBinding, bool) {
	if c == nil {
		return BrokerEvidenceBinding{}, false
	}
	c.publicationBarrier.RLock()
	defer c.publicationBarrier.RUnlock()
	c.evidenceBarrier.RLock()
	defer c.evidenceBarrier.RUnlock()
	session, ok := c.CaptureSession()
	if !ok {
		return BrokerEvidenceBinding{}, false
	}
	return BrokerEvidenceBinding{
		Session: session, OrderLifecycleGeneration: c.OrderLifecycleGeneration(),
		PortfolioProjectionGeneration: c.PortfolioProjectionGeneration(),
	}, true
}

// WithStableBrokerEvidence executes commit while structural portfolio/session
// writers and order lifecycle dispatch are excluded. It returns false without
// calling commit when binding is no longer exact.
func (c *Connector) WithStableBrokerEvidence(binding BrokerEvidenceBinding, commit func() bool) bool {
	if c == nil || commit == nil {
		return false
	}
	began := time.Now()
	c.publicationBarrier.RLock()
	defer c.publicationBarrier.RUnlock()
	c.evidenceBarrier.Lock()
	defer c.evidenceBarrier.Unlock()
	defer c.noteEvidenceHold(began, time.Now())
	if !c.SessionCurrent(binding.Session) || c.OrderLifecycleGeneration() != binding.OrderLifecycleGeneration ||
		c.PortfolioProjectionGeneration() != binding.PortfolioProjectionGeneration {
		return false
	}
	return commit()
}

// WithBrokerEvidenceMutation serializes an external owner-published identity
// change after all in-flight Connector evidence dispatch and exact-session
// broker operations have drained. It exists for daemon connector publication
// only; it does not authorize broker activity.
func (c *Connector) WithBrokerEvidenceMutation(change func()) {
	if change == nil {
		return
	}
	if c == nil {
		change()
		return
	}
	c.publicationBarrier.Lock()
	defer c.publicationBarrier.Unlock()
	c.evidenceBarrier.Lock()
	defer c.evidenceBarrier.Unlock()
	change()
}

// WithBoundBrokerSession admits operation only when binding names the current
// Connector socket session. It deliberately does not hold publication while
// operation waits in pacing or on a paused transport. Protected transports
// acquire the publication read side only for their final guarded write, where
// the exact Connection epoch remains the final pre-wire authority.
// False means binding was not current and operation was not called.
func (c *Connector) WithBoundBrokerSession(binding ConnectorSessionBinding, operation func() error) (bool, error) {
	if c == nil || operation == nil {
		return false, nil
	}
	if !c.SessionCurrent(binding) {
		return false, nil
	}
	return true, operation()
}

// isConnected checks if we have an active IBKR connection. Reconnection on
// loss is the daemon's responsibility (server.triggerReconnect); the
// connector reports honest connectivity rather than masking it with retry
// state.
func (c *Connector) isConnected() bool {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return false
	}
	return conn.IsConnected()
}

// IsConnected reports whether the Connector currently has an active broker
// connection. It does not imply that response handlers are ready; use
// [Connector.IsReady] when issuing requests.
func (c *Connector) IsConnected() bool { return c.isConnected() }

// UsingTLS reports the TLS mode the active session negotiated. False when
// disconnected or when a non-TLS handshake succeeded (possibly via fallback).
func (c *Connector) UsingTLS() bool {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return false
	}
	return conn.UsingTLS()
}

// IsReady reports whether the broker connection is established and the
// Connector's response handlers are registered.
func (c *Connector) IsReady() bool {
	c.mu.RLock()
	rd := c.ready
	c.mu.RUnlock()
	return rd && c.isConnected()
}

// CaptureSession returns the exact ready Connection object and socket epoch
// that may own a new broker-adjacent read. The token is process-local and is
// evidence for a later equality check, not durable readiness or authority.
func (c *Connector) CaptureSession() (ConnectorSessionBinding, bool) {
	if c == nil {
		return ConnectorSessionBinding{}, false
	}
	c.mu.RLock()
	conn := c.conn
	ready := c.ready
	c.mu.RUnlock()
	if !ready || conn == nil || !conn.IsConnected() {
		return ConnectorSessionBinding{}, false
	}
	return ConnectorSessionBinding{connector: c, connection: conn, epoch: conn.BrokerSessionEpoch()}, true
}

// SessionCurrent reports whether binding still names this Connector's ready
// Connection and exact socket epoch.
func (c *Connector) SessionCurrent(binding ConnectorSessionBinding) bool {
	if c == nil || binding.connector != c || binding.connection == nil {
		return false
	}
	c.mu.RLock()
	conn := c.conn
	ready := c.ready
	c.mu.RUnlock()
	return ready && conn == binding.connection && conn.IsConnected() && conn.BrokerSessionEpoch() == binding.epoch
}

// SessionReceiptCurrent reports whether binding names the Connector's exact
// installed inbound socket generation. Connecting is accepted because
// startAPI synchronously processes a small frame burst before onConnect;
// disconnected/failed/reconnecting states are never current. This does not
// authorize outbound requests.
func (c *Connector) SessionReceiptCurrent(binding ConnectorSessionBinding) bool {
	if c == nil || binding.connector != c || binding.connection == nil {
		return false
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn != binding.connection || conn.BrokerSessionEpoch() != binding.epoch {
		return false
	}
	status := conn.Status()
	return status == StatusConnecting || status == StatusConnected
}

// CaptureHistoricalSession is the historical-data compatibility spelling for
// [Connector.CaptureSession].
func (c *Connector) CaptureHistoricalSession() (HistoricalSessionBinding, bool) {
	return c.CaptureSession()
}

// HistoricalSessionCurrent is the historical-data compatibility spelling for
// [Connector.SessionCurrent].
func (c *Connector) HistoricalSessionCurrent(binding HistoricalSessionBinding) bool {
	return c.SessionCurrent(binding)
}

// ServerVersion returns the IBKR server protocol version reported by the
// gateway during the handshake. Returns 0 when no connection is established.
func (c *Connector) ServerVersion() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil {
		return 0
	}
	return c.conn.ServerVersion()
}

// registerHandlers sets up message handlers for IBKR responses.
// We keep handlers simple and thread-safe, and register them before any
// subscriptions so early messages (e.g., farm notices, nextValidId) are handled.
func (c *Connector) registerHandlers(conn *Connection) {
	if conn == nil {
		return
	}

	// Debug, not info: this fires once per Connection object, and the daemon
	// builds one per connect attempt — 4,191 of them in one day against 12
	// connections that actually handshaked, which made this the largest single
	// message in the log. A session that matters announces itself through
	// "Starting handshake" and "Connection established"; count those, never
	// this line.
	c.logDebug("Registering message handlers")
	conn.setOpenOrderSnapshotObserver(func(msgID int, fields []string, epoch uint64) {
		switch msgID {
		case msgOpenOrder:
			ev, ok := ParseOrderLifecycleEvent(fields)
			if !ok || ev.WhatIf || ev.Type != OrderLifecycleEventOpenOrder || conn.IsWhatIfOrderID(ev.OrderID) || conn.modifyPreviewActive(ev.OrderID, epoch) {
				return
			}
			c.collectOpenOrderSnapshotFrom(conn, epoch, ev)
		case msgOpenOrderEnd:
			c.finishOpenOrderSnapshotFrom(conn, epoch)
		}
	})

	// Register tick price handler (msgID 1)
	conn.RegisterHandler(1, func(fields []string) {
		c.handleTickPrice(fields)
	})

	// Register tick size handler (msgID 2)
	conn.RegisterHandler(2, func(fields []string) {
		c.handleTickSize(fields)
	})

	// Register generic tick handler (msgID 45) for items like option IV (106)
	conn.RegisterHandler(45, func(fields []string) {
		c.handleTickGeneric(fields)
	})

	// Register string tick handler (msgID 46) for values such as the last
	// trade timestamp (tick type 45) and the RTVolume payload.
	conn.RegisterHandler(msgTickString, func(fields []string) {
		c.handleTickString(fields)
	})

	// Register option computation handler (msgID 21) for greeks and model IV
	conn.RegisterHandlerAtEpoch(msgTickOptionComputation, func(fields []string, epoch uint64) {
		c.handleExactOptionRisk(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, fields)
		c.handleOptionComputation(fields)
	})

	// Register historical data handler (msgID 17) for HMDS backfill
	conn.RegisterHandler(msgHistoricalData, func(fields []string) {
		c.handleHistoricalData(fields)
	})

	// Register historical data end handler (msgID 108) to finalize empty results
	conn.RegisterHandler(msgHistoricalDataEnd, func(fields []string) {
		c.handleHistoricalDataEnd(fields)
	})

	// Register the Connector-owned error handler separately so any returned
	// outbound cleanup runs only after Connection releases its inbound epoch
	// lease. Legacy externally registered handlers still use msgID 4 below.
	conn.setErrorPostActionHandler(func(fields []string, epoch uint64) func() {
		return c.handleIBKRErrorFrom(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, fields)
	})
	conn.RegisterHandler(msgErrMsg, func([]string) {})

	// Register position handler (msgID 61)
	conn.RegisterHandler(61, func(fields []string) {
		c.handlePosition(fields)
	})

	// Register portfolio value handler (msgID 7)
	conn.RegisterHandler(7, func(fields []string) {
		c.handlePortfolioValue(fields)
	})

	// Register order lifecycle handlers (openOrder/orderStatus/execDetails).
	conn.RegisterHandlerAtEpoch(msgOpenOrder, func(fields []string, epoch uint64) {
		c.notifyOrderLifecycleFrom(conn, epoch, fields)
	})
	conn.setOrderStatusObserver(func(fields []string, epoch uint64, disposition previewStatusDisposition) {
		c.notifyOrderLifecycleReceiptFrom(conn, epoch, fields, disposition)
	})
	conn.RegisterHandler(msgOrderStatus, func([]string) {})
	conn.RegisterHandlerAtEpoch(msgExecDetails, func(fields []string, epoch uint64) {
		c.notifyOrderLifecycleFrom(conn, epoch, fields)
	})
	conn.RegisterHandler(msgOpenOrderEnd, func(fields []string) {
		// The epoch-aware Connection observer owns snapshot completion.
	})
	conn.RegisterHandler(msgExecDetailsEnd, func(fields []string) {
		// A live flight's own handler completes it; this one names the
		// ends that arrive after their flight gave up.
		c.noteLateExecDetailsEnd(fields, time.Now())
	})

	// Register system notification handler (msgID 204) for farm status changes
	conn.RegisterHandler(204, func(fields []string) {})
	conn.SetSystemNoticeHandlerAtEpochWithPostAction(func(note *systemNotification, alias reqAliasEntry, epoch uint64) func() {
		return c.processSystemNoticeFrom(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, alias, note)
	})
	conn.setNoticeLogContext(c.noticeLogContext())

	// Daily P&L streams: msgPnL (94) for account-level, msgPnLSingle (95)
	// for per-conId. Subscriptions are owned by Connector.SubscribeAccountPnL
	// / Connector.SubscribePositionDailyPnL; handlers update the connector's
	// pnl cache for non-blocking reads by AccountDailyPnL / PositionDailyPnL.
	conn.RegisterHandlerAtEpoch(msgPnL, func(fields []string, epoch uint64) {
		c.receivePnLForSession(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, func() { c.handlePnL(fields) })
	})
	conn.RegisterHandlerAtEpoch(msgPnLSingle, func(fields []string, epoch uint64) {
		c.receivePnLForSession(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, func() { c.handlePnLSingle(fields) })
	})
}

func (c *Connector) parserContext(symbol string) string {
	conn := c.conn
	if conn == nil {
		return ""
	}
	return conn.parserContext(symbol)
}

func defaultHistoricalWhat(secType string) string {
	switch strings.ToUpper(secType) {
	case "CMDTY", "CASH":
		// CASH has no consolidated trade tape on IBKR; reqHistoricalData
		// requires MIDPOINT for FX pairs. CMDTY follows the same rule
		// because it is also a non-trading reference series.
		return "MIDPOINT"
	default:
		// Indices publish their values as TRADES and quote no bid/ask, so
		// MIDPOINT is only their alternate: asking it first costs a paced
		// request that IBKR answers with 162.
		return "TRADES"
	}
}
