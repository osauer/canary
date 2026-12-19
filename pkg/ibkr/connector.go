// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v3/internal/logepisode"
	"github.com/osauer/canary/v3/pkg/ibkr/internal/logging"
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

// DataFarmStatus describes the latest notice observed for one IBKR data farm.
// Type identifies the farm category, Status is one of "ok", "inactive",
// "disconnected", or "broken", and AsOf is the local observation time.
type DataFarmStatus struct {
	Name    string
	Type    string
	Status  string
	Code    int
	Message string
	AsOf    time.Time
	// impairedSince is when the current break began; repeated break notices
	// keep it while AsOf follows the latest notice.
	impairedSince time.Time
	// warned marks a break that has lasted dataFarmBreakAttention and drawn
	// its one WARN; its recovery then warns too, with the duration.
	warned bool
}

// dataFarmBreakAttention is how long a data-farm break lasts before it is
// worth a WARN. IBKR's maintenance windows flap farms for seconds at a time,
// two lines per farm per flap (over forty on the weekend morning of
// 2026-10-04); a break that outlives this is the one that holds requests.
const dataFarmBreakAttention = 5 * time.Minute

// DataFarmStatuses returns a detached snapshot of tracked farm notices.
func (c *Connector) DataFarmStatuses() []DataFarmStatus {
	if c == nil {
		return nil
	}
	c.dataFarmMu.RLock()
	out := make([]DataFarmStatus, 0, len(c.dataFarms))
	for _, farm := range c.dataFarms {
		out = append(out, farm)
	}
	c.dataFarmMu.RUnlock()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Name < out[j].Name
	})
	return out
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

// Subscription holds the latest values for one streaming market-data request.
type Subscription struct {
	exactContract                         Contract
	exactSession                          ConnectorSessionBinding
	optionRisk                            *OptionRiskMeasurement
	LastAt, BidAt, AskAt, MarkAt, CloseAt time.Time
	Symbol                                string
	// SessionEpoch is set for exact-session subscriptions. Zero identifies a
	// legacy/shared subscription that cannot satisfy broker-write authority.
	SessionEpoch uint64
	// Right is the normalized option right for option-leg subscriptions.
	Right     string
	ReqID     int
	Fields    []string
	LastPrice float64
	Bid       float64
	Ask       float64
	// MarkPrice is tick 37, which may be the only price for some indices.
	MarkPrice      float64
	BidSize        int64
	AskSize        int64
	Volume         int64
	VolumeObserved bool
	VolumeAt       time.Time
	AvgVolume      int64
	// OpenInt is the option open interest at this contract: tick 27
	// (callOpenInterest) for CALL legs, tick 28 (putOpenInterest) for
	// PUT legs. The gateway also emits a zero-valued companion tick for
	// the opposite right, so only the tick matching Right is committed.
	// OpenIntObserved distinguishes "gateway sent zero OI for this right"
	// from "gateway has not delivered the matching OI tick yet".
	OpenInt         int64
	OpenIntObserved bool
	// ShortableShares is wire tick 89 (a tickSize), delivered for the
	// generic-tick-236 request; ShortableObserved distinguishes a real zero.
	ShortableShares   int64
	ShortableObserved bool
	// ShortableTickAt is when this process last received shortable-share tick 89.
	ShortableTickAt time.Time
	PrevClose       float64
	Open            float64
	High            float64
	Low             float64
	// Week-range highs/lows arrive via generic tick 165.
	Week13Low  float64
	Week13High float64
	Week26Low  float64
	Week26High float64
	Week52Low  float64
	Week52High float64
	// LastTradeTime is the Unix timestamp carried by tick-string type 45 or 88.
	LastTradeTime time.Time
	// LastTickAt is when this process last received a tick message from the
	// gateway on this subscription. Unlike LastTime it is never seeded at
	// subscribe time and never advanced by subscription bookkeeping, so a
	// zero value means no tick has arrived, and it tells a live receipt apart
	// from subscription bookkeeping.
	LastTickAt time.Time
	// LastPriceTickAt is when this process last accepted a positive price tick
	// from the gateway on this subscription. It is never seeded at subscribe
	// time and does not advance for blank or rejected price payloads, size,
	// volume, IV, or last-trade-time ticks. RTVolume advances it only when that
	// payload carries a positive last price. It is an arrival instant, not when the
	// broker value was struck; frozen data can arrive now with an older trade time.
	LastPriceTickAt time.Time
	// IV is the option implied volatility tick (generic tick 106), present
	// only when requested, stored as a fraction such as 0.30.
	IV float64
	// bidYield, askYield and lastYield are a bond's yield ticks (bond.go);
	// nil until the gateway sends one.
	bidYield, askYield, lastYield *float64
	// LastTime is the subscription re-request staleness clock.
	LastTime time.Time
	Observed bool // true once we receive any tick for this reqID
	// RejectCh receives a [SubscriptionRejection] when the gateway returns
	// a terminal error for this reqID (codes 200, 320, 321, 322, 354,
	// 10197) — "the subscription will never produce ticks" semantics.
	// Buffered one; the receipt producer never blocks on a full channel.
	RejectCh chan SubscriptionRejection
	// Option readers share one line until the final matching reader leaves.
	optionReaders int
	optionSession ConnectorSessionBinding
	// BriefQuote readers share an existing line without tearing it down when
	// another subscriber (externalReaders > 0) holds it.
	briefReaders    int
	externalReaders int
	// readCurrency is the currency a symbol subscription was sent in, after
	// the read route settled it (routeListingForRead): a held Hong Kong
	// listing quoted by bare symbol prices in HKD, whatever the symbol's
	// default said.
	readCurrency string
	// replaySpec records the wire form of this subscription so the 1101
	// backend-recovery path can re-issue it: IBKR code 1101 means the
	// TWS<->IBKR link was restored with server-side subscriptions LOST,
	// so the old reqID will not tick again. Nil for exact-session subscriptions.
	replaySpec *mdReplaySpec
	// replayedAfter10197 bounds competing-session recovery to one replay.
	replayedAfter10197 bool
	delayedFallback    bool
	delayedTicks       bool
	liveRetryTimer     *time.Timer
	liveRetryAt        time.Time // when liveRetryTimer re-probes the live feed
	previousQuote      *Subscription
	previousDataType   int
	// rejectedReqID records the reqID the gateway reported dead via a
	// terminal subscription error such as 200, 354, or 10197: the server
	// tears the ticker down itself, so a wire CancelMarketData for that
	// exact reqID only draws error 300 "Can't find EId". Stored as the
	// reqID (not a bool) so a refresh or recovery that re-issues the
	// subscription under a new reqID naturally re-arms the cancel. See
	// wireCancelNeeded.
	rejectedReqID int
	// fallbackRefusal is the 354 that moved this line to the delayed feed.
	// MarketDataAbsences discloses it once the line serves a delayed price and
	// no suppressing absence record names the key, as after a farm-impairment
	// veto; it never gates a request.
	fallbackRefusal *marketDataAbsence
}

// wireCancelNeeded reports whether sub still names a gateway-side
// subscription that needs a wire CancelMarketData on teardown. False when
// the gateway already killed this exact reqID via a terminal rejection —
// the rate-limiter slot is released separately (idempotently) in that
// case, never skipped (2026-05-21 slot-leak lesson).
func wireCancelNeeded(sub *Subscription) bool {
	return sub != nil && sub.ReqID != 0 && sub.ReqID != sub.rejectedReqID
}

// SubscriptionRejection records a terminal IBKR error for a market-data
// subscription. Message is untrusted broker text.
type SubscriptionRejection struct {
	Code    int
	Message string
}

// terminalSubscriptionErrorCodes is the set of IBKR error codes that
// guarantee the subscription will never produce ticks. The error handler
// pushes a [SubscriptionRejection] on these codes so in-flight pollers
// can abort within milliseconds.
//
//   - 200   "No security definition has been found for the request"
//   - 320   "Server error when reading request" (bad ticker/exchange)
//   - 321   "Server error when validating request"
//   - 322   "Error processing request" (duplicate ticker ID)
//   - 354   "Requested market data is not subscribed" (entitlement gap)
//   - 10197 "Competing live session blocks live data" — handler also
//     forces delayed mode and replays a shared subscription because the
//     original reqID is dead.
func isTerminalSubscriptionError(code int) bool {
	switch code {
	case 200, 320, 321, 322, 354, 10197:
		return true
	}
	return false
}

// marketDataAbsenceRetry bounds terminal-rejection suppression.
const marketDataAbsenceRetry = 30 * time.Minute

// entitlementGapMemory bounds how long a warned 354 keeps its repeat probes at
// INFO. A gap the account closes mid-day is honestly re-probed at the next
// retry window either way; this only decides the log level of the echo.
const entitlementGapMemory = 24 * time.Hour

// exactQuoteKeyMarker separates an exact-session quote's per-request sequence
// from its instrument key (SubscribeMarketDataWithContractForSession).
const exactQuoteKeyMarker = "|EXACT:"

// entitlementGapKey is the warned-gap memory's key for a subscription key,
// used for a request without a recorded contract and for gaps recorded before
// 2026-10-12 (see entitlementGapInstrumentKey for the live key). An
// exact-session quote's key carries a fresh sequence per request, so the
// memory drops it: every preview of one instrument then shares one gap. Only
// the log memory is keyed this way; the absence verdict stays per request, so
// a gap recorded here never blocks an order-preview quote.
func entitlementGapKey(key string) string {
	base, _, _ := strings.Cut(key, exactQuoteKeyMarker)
	return base
}

// entitlementGapInstrumentKey names the instrument a 354 refused, from the
// contract the request carried: symbol, security type and currency, e.g.
// "NDX IND USD" or "SPX OPT USD". The connection keeps a request's contract
// for its lifetime, so a notice that lands after its requester released the
// line still names it. Every option of one class shares the key, as they
// share the subscription the refusal is about. Empty without a symbol.
func entitlementGapInstrumentKey(alias reqAliasEntry) string {
	symbol := strings.ToUpper(strings.TrimSpace(alias.symbol))
	if symbol == "" {
		return ""
	}
	secType := strings.ToUpper(strings.TrimSpace(alias.secType))
	if secType == "" {
		secType = "STK"
	}
	currency := strings.ToUpper(strings.TrimSpace(alias.currency))
	if currency == "" {
		currency = "USD"
	}
	return symbol + " " + secType + " " + currency
}

// inactiveMarkTTL bounds an inactive mark the same way marketDataAbsenceRetry
// bounds an entitlement rejection: suppression is a cache, not a verdict.
// Marks are in-memory only — a false mark formed while the gateway answered
// "no security definition" for everything (nightly-reset wedge, observed
// 2026-07-08 marking several held symbols and VIX) heals at min(TTL, reconnect
// rebuild) instead of persisting until a human edits state by hand. A
// genuinely dead name (delisting, ~one per weeks) pays two confirmation
// errors per TTL window per Connector — the same trade the absence memory
// accepted in writing.
const inactiveMarkTTL = 12 * time.Hour

type marketDataAbsence struct {
	code             int
	message          string
	at               time.Time
	delayedAttemptAt time.Time
	delayedAvailable bool
}

// MarketDataAbsenceError reports that a recent terminal entitlement rejection
// is suppressing another request for the same route key. ObservedAt and RetryAt
// are local times; Message is untrusted broker text.
type MarketDataAbsenceError struct {
	Key                string
	Code               int
	Message            string
	ObservedAt         time.Time
	RetryAt            time.Time
	FallbackDataType   int
	FallbackReceivedAt time.Time
}

// Error returns a concise description of the suppressed market-data request.
func (e *MarketDataAbsenceError) Error() string {
	return fmt.Sprintf("market data for %s unavailable (IBKR %d at %s; retry after %s)",
		e.Key, e.Code, e.ObservedAt.Format("15:04:05"), e.RetryAt.Format("15:04:05"))
}

func (c *Connector) absenceClock() time.Time {
	if c.absenceNow != nil {
		return c.absenceNow()
	}
	return time.Now()
}

// rememberMarketDataAbsence records a terminal entitlement rejection for a
// subscription key. Logged at Info once per window so the log shows one
// honest probe per key per marketDataAbsenceRetry instead of a churn loop.
func (c *Connector) rememberMarketDataAbsence(key string, code int, message string) {
	now := c.absenceClock()
	c.absenceMu.Lock()
	if c.mktDataAbsent == nil {
		c.mktDataAbsent = make(map[string]marketDataAbsence)
	}
	prev, had := c.mktDataAbsent[key]
	c.mktDataAbsent[key] = marketDataAbsence{code: code, message: message, at: now}
	c.absenceMu.Unlock()
	if !had || now.Sub(prev.at) >= marketDataAbsenceRetry {
		c.logInfo("Market data for %s rejected (code %d); suppressing resubscribes for %s", key, code, marketDataAbsenceRetry)
	}
}

// rememberEntitlementGap records a warned 354 in the log memory under the key
// knownEntitlementGap judged its line by (entitlementGapNoticeKey). It is
// independent of the absence verdict: the line has warned either way.
func (c *Connector) rememberEntitlementGap(key string) {
	if key == "" {
		return
	}
	now := c.absenceClock()
	c.absenceMu.Lock()
	c.recordEntitlementGapLocked(key, now)
	c.absenceMu.Unlock()
}

// recordEntitlementGapLocked starts a key's memory window unless one is
// running. Caller holds absenceMu.
func (c *Connector) recordEntitlementGapLocked(key string, now time.Time) {
	key = entitlementGapKey(key)
	if c.entitlementGapWarned == nil {
		c.entitlementGapWarned = make(map[string]time.Time)
	}
	if first, ok := c.entitlementGapWarned[key]; !ok || now.Sub(first) >= entitlementGapMemory {
		c.entitlementGapWarned[key] = now
	}
}

// knownEntitlementGap reports whether a 354 for reqID repeats a gap this
// connector (or the one it inherited from) already warned about. The first
// rejection of a key keeps its warning; the wire echo of every later probe
// inside entitlementGapMemory is INFO.
//
// Owner decision (Oliver, 2026-10-08 07:15 CEST): a code-354 "market data not
// subscribed" notice warns once per subscription key per 24 h; repeats inside
// the window log at INFO, remembered across reconnects and daemon restarts.
// This replaces the 2026-10-03 rule that warned again after every daemon
// start. The memory is recorded even while a data farm is impaired: the farm
// veto gates only the absence verdict, never whether a line that warned is
// remembered.
//
// Owner instruction (Oliver, 2026-10-12 06:40 CEST): the one warning per 24 h
// must hold. It did not: the memory was keyed by the connector's subscription
// key, which exists only while the requester holds its line, and a 354 often
// lands after a short probe released it (borrow-inventory probes poll for
// 2.5 s), and option lines have no such key at all. Those lines warned and
// were never remembered, so every repeat warned again: 285 WARN lines with
// no repeat at INFO, and an empty recorded document. The memory now keys the
// instrument the request named (entitlementGapNoticeKey), whoever still holds
// the line.
func (c *Connector) knownEntitlementGap(reqID int, alias reqAliasEntry) bool {
	key := c.entitlementGapNoticeKey(reqID, alias)
	if key == "" {
		return false
	}
	now := c.absenceClock()
	c.absenceMu.Lock()
	defer c.absenceMu.Unlock()
	first, ok := c.entitlementGapWarned[key]
	if !ok {
		return false
	}
	if now.Sub(first) >= entitlementGapMemory {
		delete(c.entitlementGapWarned, key)
		return false
	}
	return true
}

// entitlementGapNoticeKey is the warned-gap memory's key for a 354 on reqID:
// the instrument the request named (entitlementGapInstrumentKey), else, for a
// request without a recorded contract, its subscription key with an
// exact-session sequence dropped (entitlementGapKey). The line's severity and
// the record use this one key, so a gap that warned is the gap remembered.
func (c *Connector) entitlementGapNoticeKey(reqID int, alias reqAliasEntry) string {
	if key := entitlementGapInstrumentKey(alias); key != "" {
		return key
	}
	return entitlementGapKey(c.subscriptionMissKeyForNotice(reqID, alias))
}

// backendLinkBroken is true from a 1100 or 2110 until the 1101/1102 restore:
// the backend latch, or the connectivity farm row that 2110 writes and only a
// connectivity notice clears (see recordDataFarmNotice).
func (c *Connector) backendLinkBroken() bool {
	if down, _ := c.backendConnectivityDown(); down {
		return true
	}
	c.dataFarmMu.RLock()
	defer c.dataFarmMu.RUnlock()
	for _, farm := range c.dataFarms {
		if farm.Type == "connectivity" && farm.Status == "broken" {
			return true
		}
	}
	return false
}

// backendLinkUnsettled is true while the link is broken and for
// BackendRestoreSettle after its 1101/1102 restore.
func (c *Connector) backendLinkUnsettled() bool {
	if c.backendLinkBroken() {
		return true
	}
	down, at := c.backendConnectivityDown()
	return !down && !at.IsZero() && c.absenceClock().Sub(at) < BackendRestoreSettle
}

// noticeLogContext is the connector's view for wire-notice severity.
func (c *Connector) noticeLogContext() noticeLogContext {
	return noticeLogContext{backendLinkDown: c.backendLinkBroken, backendLinkUnsettled: c.backendLinkUnsettled, knownEntitlementGap: c.knownEntitlementGap}
}

// MarketDataMemory is the connector-independent part of the entitlement
// memory: terminal 354 absences still inside their retry window and the keys
// whose entitlement gap already warned. A successor connector inherits it so a
// reconnect neither re-probes a fresh gap nor warns about a known one again.
// It carries subscription and instrument keys and broker notice text, never
// account data.
type MarketDataMemory struct {
	absences  map[string]marketDataAbsence
	gapWarned map[string]time.Time
}

// ExportMarketDataMemory snapshots the live entitlement memory for a successor.
func (c *Connector) ExportMarketDataMemory() MarketDataMemory {
	if c == nil {
		return MarketDataMemory{}
	}
	now := c.absenceClock()
	c.absenceMu.Lock()
	defer c.absenceMu.Unlock()
	m := MarketDataMemory{absences: make(map[string]marketDataAbsence, len(c.mktDataAbsent)), gapWarned: make(map[string]time.Time, len(c.entitlementGapWarned))}
	for key, entry := range c.mktDataAbsent {
		if now.Sub(entry.at) < marketDataAbsenceRetry {
			m.absences[key] = entry
		}
	}
	for key, first := range c.entitlementGapWarned {
		if now.Sub(first) < entitlementGapMemory {
			m.gapWarned[key] = first
		}
	}
	return m
}

// EntitlementGaps returns the subscription keys whose entitlement gap has
// warned and when each first did, for a daemon that keeps them across
// restarts. The keys name contracts, never accounts.
func (m MarketDataMemory) EntitlementGaps() map[string]time.Time {
	return maps.Clone(m.gapWarned)
}

// WithEntitlementGaps returns m with recorded gaps added; a gap m already
// holds keeps its own time. Keys are normalised as the connector keys them,
// so a record holding one exact-session key per preview (written before
// 2026-10-08) merges into one gap per instrument at its earliest time. Lapsed
// gaps are dropped when a connector exports.
func (m MarketDataMemory) WithEntitlementGaps(gaps map[string]time.Time) MarketDataMemory {
	merged := maps.Clone(m.gapWarned)
	if merged == nil {
		merged = make(map[string]time.Time, len(gaps))
	}
	added := make(map[string]time.Time, len(gaps))
	for key, first := range gaps {
		key = entitlementGapKey(key)
		if _, held := merged[key]; held {
			continue
		}
		if prev, ok := added[key]; !ok || first.Before(prev) {
			added[key] = first
		}
	}
	maps.Copy(merged, added)
	m.gapWarned = merged
	return m
}

// InheritMarketDataMemory seeds a connector before it starts. Entries the
// connector already holds win, so its own observations are never overwritten.
func (c *Connector) InheritMarketDataMemory(m MarketDataMemory) {
	if c == nil || (len(m.absences) == 0 && len(m.gapWarned) == 0) {
		return
	}
	c.absenceMu.Lock()
	defer c.absenceMu.Unlock()
	if c.mktDataAbsent == nil {
		c.mktDataAbsent = make(map[string]marketDataAbsence, len(m.absences))
	}
	for key, entry := range m.absences {
		if _, ok := c.mktDataAbsent[key]; !ok {
			c.mktDataAbsent[key] = entry
		}
	}
	if c.entitlementGapWarned == nil {
		c.entitlementGapWarned = make(map[string]time.Time, len(m.gapWarned))
	}
	for key, first := range m.gapWarned {
		if _, ok := c.entitlementGapWarned[key]; !ok {
			c.entitlementGapWarned[key] = first
		}
	}
}

// marketDataAbsenceFor returns the active absence record for key, or nil.
func (c *Connector) marketDataAbsenceFor(key string) *MarketDataAbsenceError {
	now := c.absenceClock()
	c.absenceMu.Lock()
	defer c.absenceMu.Unlock()
	entry, ok := c.mktDataAbsent[key]
	if !ok {
		return nil
	}
	if now.Sub(entry.at) >= marketDataAbsenceRetry {
		delete(c.mktDataAbsent, key)
		return nil
	}
	report := marketDataAbsenceReport(key, entry)
	return &report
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

// servedDelayedQuote reports the delayed feed type and price clock of the
// delayed price that sub, or the prior line it keeps showing during a live
// re-probe, has actually served. Both are zero when no delayed price has been
// served. The caller holds subMu.
func (c *Connector) servedDelayedQuote(sub *Subscription) (int, time.Time) {
	if sub == nil {
		return 0, time.Time{}
	}
	dt := c.subscriptionDataType(sub)
	if sub.previousQuote != nil && sub.LastPriceTickAt.IsZero() {
		dt, sub = sub.previousDataType, sub.previousQuote
	}
	if (dt == 3 || dt == 4) && !sub.LastPriceTickAt.IsZero() {
		return dt, sub.LastPriceTickAt
	}
	return 0, time.Time{}
}

// marketDataAbsenceReport projects one in-window refusal for key onto the
// exported report shape; delayed-feed evidence is added by the caller.
func marketDataAbsenceReport(key string, entry marketDataAbsence) MarketDataAbsenceError {
	return MarketDataAbsenceError{
		Key:        key,
		Code:       entry.code,
		Message:    entry.message,
		ObservedAt: entry.at,
		RetryAt:    entry.at.Add(marketDataAbsenceRetry),
	}
}

// Definition-miss probe backoff: first miss earns the floor, each repeat
// doubles it up to the cap. The floor keeps a nightly-reset wedge (gateway
// answering code 200 for everything, observed 2026-07-08) recoverable within
// a minute of the session healing, while the cap bounds a permanently
// unresolvable contract to two honest probes an hour instead of an unbounded
// retry loop (observed 2026-08-13: one delisted held symbol, 3,265 code-200
// warnings in a night because farm impairment vetoed the inactive mark).
const (
	contractMissBackoffFloor = time.Minute
	contractMissBackoffCap   = 30 * time.Minute
)

type contractResolutionMiss struct {
	at      time.Time
	backoff time.Duration
}

// ContractResolutionMissError reports that a recent broker "no security
// definition" answer is suppressing re-resolution of a symbol until RetryAt.
// It unwraps to ErrContractNoDefinition so existing classification holds.
type ContractResolutionMissError struct {
	Symbol  string
	MissAt  time.Time
	RetryAt time.Time
}

// Error describes the suppressed resolution attempt and its retry boundary.
func (e *ContractResolutionMissError) Error() string {
	return fmt.Sprintf("no security definition for %s (IBKR 200 at %s; retry after %s)",
		e.Symbol, e.MissAt.Format("15:04:05"), e.RetryAt.Format("15:04:05"))
}

// Unwrap classifies the miss as the broker's definitive missing-contract
// verdict for errors.Is callers.
func (e *ContractResolutionMissError) Unwrap() error { return ErrContractNoDefinition }

func (c *Connector) contractMissClock() time.Time {
	if c.contractMissNow != nil {
		return c.contractMissNow()
	}
	return time.Now()
}

// contractResolutionMissFor returns the active miss record for symbol, or nil
// once the backoff has expired. Expired entries stay in the map (cleared only
// by a successful resolution) so the next recorded miss keeps escalating
// instead of restarting from the floor.
func (c *Connector) contractResolutionMissFor(symbol string) *ContractResolutionMissError {
	now := c.contractMissClock()
	c.contractMissMu.Lock()
	defer c.contractMissMu.Unlock()
	entry, ok := c.contractMisses[symbol]
	if !ok || now.Sub(entry.at) >= entry.backoff {
		return nil
	}
	return &ContractResolutionMissError{
		Symbol:  symbol,
		MissAt:  entry.at,
		RetryAt: entry.at.Add(entry.backoff),
	}
}

// recordContractResolutionMiss notes a definitive broker code-200 answer for
// symbol. Escalation applies even while a farm is impaired: unlike the 12-hour
// inactive mark (which impairment rightly vetoes), the worst false-miss cost
// here is one ≤30-minute probe delay that clears itself on the next success,
// while the flapping nights that keep farms impaired for hours are exactly
// when an unresolvable symbol otherwise retries unbounded.
func (c *Connector) recordContractResolutionMiss(symbol string) {
	now := c.contractMissClock()
	c.contractMissMu.Lock()
	if c.contractMisses == nil {
		c.contractMisses = make(map[string]contractResolutionMiss)
	}
	backoff := contractMissBackoffFloor
	if prev, ok := c.contractMisses[symbol]; ok {
		if now.Sub(prev.at) < prev.backoff {
			// A concurrent in-flight request failing inside the same window
			// is the same probe, not evidence for escalation.
			c.contractMissMu.Unlock()
			return
		}
		backoff = min(prev.backoff*2, contractMissBackoffCap)
	}
	c.contractMisses[symbol] = contractResolutionMiss{at: now, backoff: backoff}
	c.contractMissMu.Unlock()
	c.logInfo("Contract resolution for %s rejected (code 200); suppressing re-resolution for %s", symbol, backoff)
}

func (c *Connector) clearContractResolutionMiss(symbol string) {
	c.contractMissMu.Lock()
	delete(c.contractMisses, symbol)
	c.contractMissMu.Unlock()
}

// farmRecoverySettleWindow keeps the impairment verdict standing after a
// farm reports OK. TWS flushes answers to requests queued during an outage
// as a burst around the status transition, and those answers carry
// outage-era verdicts: on 2026-07-29 the per-farm break notices for the
// 16:24 outage arrived 4s AFTER the queued code=200 burst they explain, and
// the 16:22 flap healed every farm within seconds of breaking it. A window
// after the last impaired->ok transition absorbs both edges; a genuinely
// dead symbol just confirms one settle window later.
const farmRecoverySettleWindow = time.Minute

// BackendRestoreSettle is how long after a backend-link restore the answers
// TWS flushes for requests the loss cut still count as the outage's echoes.
// It reuses the farm recovery settle: the same flush, the same bound.
const BackendRestoreSettle = farmRecoverySettleWindow

func farmStatusImpaired(status string) bool {
	return status == "disconnected" || status == "broken"
}

// HistoricalBarFarmOutageAnnounced reports whether a historical bar farm
// (an HMDS farm; fundfarm serves fundamentals, not bars) is still broken
// after its break drew the one WARN warnLongDataFarmBreaks gives a break
// that lasts. Bar requests it serves time out until it recovers, and the
// recovery warns too, so their requesters can join the announcement.
func (c *Connector) HistoricalBarFarmOutageAnnounced() bool {
	if c == nil {
		return false
	}
	c.dataFarmMu.RLock()
	defer c.dataFarmMu.RUnlock()
	for _, farm := range c.dataFarms {
		if farm.Type == "historical" && strings.Contains(farm.Name, "hmds") && farm.warned && farmStatusImpaired(farm.Status) {
			return true
		}
	}
	return false
}

// marketDataFarmImpaired reports whether any market-data (or TWS-server
// connectivity) farm is currently disconnected/broken, or recovered less
// than farmRecoverySettleWindow ago. Absence recording is gated on this: a
// 354 raised while a farm is bouncing says nothing about entitlement, and
// remembering it would blind an entitled name (the SPY/zero-gamma worst
// case) for a full retry window — a farm bounce does not rebuild the
// Connector, so the reconnect-clears-memory path would not save it.
// "inactive" farms stay eligible: that status is the normal off-hours idle
// state, not an outage.
func (c *Connector) marketDataFarmImpaired() bool {
	c.dataFarmMu.RLock()
	defer c.dataFarmMu.RUnlock()
	if !c.farmRecoveryAt.IsZero() && time.Since(c.farmRecoveryAt) < farmRecoverySettleWindow {
		return true
	}
	for _, farm := range c.dataFarms {
		switch farm.Type {
		case "market", "connectivity", "security_definition", "historical":
			if farmStatusImpaired(farm.Status) {
				return true
			}
		}
	}
	return false
}

const (
	contractHydrationWait  = 2 * time.Second
	contractHydrationPoll  = 25 * time.Millisecond
	contractHydrationGrace = 5 * time.Second
)

// HistoricalBar represents one OHLC bar returned by IBKR historical market
// data. Prices and Average use the contract's price units; Volume is the
// broker-reported volume. Time is parsed best-effort and is zero when parsing
// fails, while Date always retains the original broker value.
type HistoricalBar struct {
	Time     time.Time
	Date     string
	Open     float64
	High     float64
	Low      float64
	Close    float64
	Volume   int64
	Average  float64
	BarCount int
}

const minServerVerHistoricalDataEnd = 196

type historicalResult struct {
	start string
	end   string
	bars  []HistoricalBar
	err   error
}

type historicalRequest struct {
	sentAt                     time.Time
	maxBars                    int
	intraday                   bool
	symbol                     string
	result                     chan historicalResult
	strictDaily                bool
	waitForEnd                 bool
	requestOwnsNoticeCollision bool
	connection                 *Connection
	epoch                      uint64
	requireEpoch               bool
	bufferedBars               []HistoricalBar
	bufferedErr                error
}

type historicalExactFlight struct {
	done        chan struct{}
	connection  *Connection
	epoch       uint64
	completedAt time.Time
	expiresAt   time.Time
	bars        []HistoricalBar
	route       Contract
	err         error
}

const (
	historicalIdenticalRequestCooldown = 15 * time.Second
	historicalFeeRateBackendTimeout    = 45 * time.Second
	historicalExactRouteBackendTimeout = 5 * time.Second
	historicalExactRouteSuccessTTL     = 30 * time.Minute
)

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

// Historical failure categories are connector-authored classifications. They
// intentionally contain no broker prose and let daemon callers map failures
// onto their typed cross-surface contract without stringifying an error.
const (
	HistoricalFailureNotEntitled         = "not_entitled"
	HistoricalFailureNoData              = "no_data"
	HistoricalFailurePacing              = "pacing"
	HistoricalFailureGatewayUnavailable  = "gateway_unavailable"
	HistoricalFailureContractUnavailable = "contract_unavailable"
	HistoricalFailureProtocolRejected    = "protocol_rejected"
	HistoricalFailureInvalidPayload      = "invalid_payload"
)

// HistoricalRequestError reports a broker error from a historical-data
// request. RetryAfter is zero when the connector has no retry delay to suggest,
// and Message is untrusted broker text.
type HistoricalRequestError struct {
	Code       int
	Message    string
	RetryAfter time.Duration
	Category   string
}

// Error returns the broker message when present, otherwise a code-based description.
func (e *HistoricalRequestError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Category != "" {
		return "historical data " + e.Category
	}
	return fmt.Sprintf("historical data error %d", e.Code)
}

// Is reports a code-200 history rejection as [ErrContractNoDefinition]: the
// broker cannot define the contract as described, the same verdict a
// contract-details miss carries, so callers classify both alike. The code
// alone decides, as the redacted form of this error keeps no message.
func (e *HistoricalRequestError) Is(target error) bool {
	return target == ErrContractNoDefinition && (e.Code == 200 || historicalUnknownContract(e))
}

// historicalUnknownContract reports IBKR's code 162 "Unknown contract": the
// history service no longer knows the contract, the same verdict as a code
// 200 (WHLR, 2026-10-29, asked six times every five minutes as a route
// failure).
func historicalUnknownContract(e *HistoricalRequestError) bool {
	return e != nil && e.Code == 162 && strings.Contains(strings.ToUpper(e.Message), "UNKNOWN CONTRACT")
}

// HistoricalDataValidationError reports a connector-authored validation
// failure. Reason is an allowlisted token and never includes broker payload.
type HistoricalDataValidationError struct {
	Reason string
}

// Error returns a fixed connector-authored description and the allowlisted
// reason token; it never returns raw broker payload text.
func (e *HistoricalDataValidationError) Error() string {
	if e == nil || e.Reason == "" {
		return "historical data validation failed"
	}
	return "historical data validation failed: " + e.Reason
}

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

func (c *Connector) inactiveReason(symbol string) (string, bool) {
	c.inactiveMu.RLock()
	if reason, reviewed := reviewedTerminalMatch(c.reviewedTerminal, symbol); reviewed {
		c.inactiveMu.RUnlock()
		return reason, true
	}
	state, ok := c.inactiveSymbols[symbol]
	c.inactiveMu.RUnlock()
	if !ok {
		return "", false
	}
	// Lazy TTL expiry, mirroring the absence memory: an expired mark is
	// deleted on read and the name earns a fresh probe; re-marking needs a
	// fresh 2-in-10-min confirmation.
	if time.Since(state.markedAt) > inactiveMarkTTL {
		c.inactiveMu.Lock()
		if cur, still := c.inactiveSymbols[symbol]; still && cur.markedAt.Equal(state.markedAt) {
			delete(c.inactiveSymbols, symbol)
		}
		c.inactiveMu.Unlock()
		return "", false
	}
	return state.reason, true
}

// InactiveReason reports an unexpired in-memory inactivity mark for symbol,
// or its membership in the reviewed terminal set (see
// [Connector.SetReviewedTerminal]). It performs no broker request. The boolean
// is false when no mark exists or the mark has expired; a heuristic mark's
// reason is untrusted broker text.
func (c *Connector) InactiveReason(symbol string) (string, bool) {
	if symbol == "" {
		return "", false
	}
	if reason, ok := c.inactiveReason(symbol); ok {
		return reason, true
	}
	upper := strings.ToUpper(symbol)
	if upper != symbol {
		return c.inactiveReason(upper)
	}
	return "", false
}

// IsSymbolInactive reports whether symbol has an unexpired in-memory
// inactivity mark. It performs no broker request.
func (c *Connector) IsSymbolInactive(symbol string) bool {
	_, inactive := c.InactiveReason(symbol)
	return inactive
}

func (c *Connector) hasActiveContract(symbol string) bool {
	symbol = strings.ToUpper(symbol)
	c.contractMu.RLock()
	detail, ok := c.contractCache[symbol]
	c.contractMu.RUnlock()
	return ok && detail.ConID != 0
}

func (c *Connector) clearInactiveCandidate(symbol string) {
	c.inactiveMu.Lock()
	if c.inactiveCandidates != nil {
		delete(c.inactiveCandidates, strings.ToUpper(symbol))
	}
	c.inactiveMu.Unlock()
}

// inactiveConfirmations and inactiveCandidateWindow gate the in-memory
// inactive mark: a definition error must repeat within the window before a
// key is suppressed. A single code-200/162 is routinely transient (gateway
// hiccup, contract-cache race) — observed 2026-06-11 on the currency-ledger
// FX repair path, where one transient 200 suppressed an IDEALPRO route for
// the connector's lifetime. Inactive means delisted/unknown contract
// (docs/docs/internals/architecture.md), and steady pollers re-request every cycle, so a
// genuinely dead name confirms within a couple of poll intervals.
const (
	inactiveConfirmations   = 2
	inactiveCandidateWindow = 10 * time.Minute
)

func joinPostActions(first, second func()) func() {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		return func() {
			first()
			second()
		}
	}
}

// registerInactiveCandidatePostAction performs only local state mutation and
// returns any broker-side subscription cleanup to its caller. Socket readers
// run the action after releasing inbound/publication/evidence leases.
func (c *Connector) registerInactiveCandidatePostAction(symbol, reason string) (bool, func()) {
	if symbol == "" {
		return false, nil
	}
	// Choke-point farm guard: both write paths (subscription notices AND
	// historical failures) converge here. While any tracked farm is
	// impaired the gateway's definition errors are a session verdict, not
	// a contract verdict — counting them is how a nightly-reset wedge
	// marked held names and VIX inactive (2026-07-08).
	if c.marketDataFarmImpaired() {
		return false, nil
	}
	symbol = strings.ToUpper(symbol)

	upperReason := strings.ToUpper(reason)
	definitionDead := strings.Contains(upperReason, "NO SECURITY DEFINITION") || strings.Contains(upperReason, "NO DATA")
	// An actively cached contract vetoes non-definition reasons outright.
	// Definition-grade errors still count toward the confirmation
	// threshold below — they no longer mark on first sight.
	if c.hasActiveContract(symbol) && !definitionDead {
		c.clearInactiveCandidate(symbol)
		return false, nil
	}

	reason = strings.TrimSpace(reason)
	now := time.Now()
	c.inactiveMu.Lock()
	if c.inactiveSymbols != nil {
		if _, exists := c.inactiveSymbols[symbol]; exists {
			c.inactiveMu.Unlock()
			return true, nil
		}
	}
	if c.inactiveCandidates == nil {
		c.inactiveCandidates = make(map[string]inactiveCandidateState)
	}
	state := c.inactiveCandidates[symbol]
	if !state.lastUpdated.IsZero() && now.Sub(state.lastUpdated) > inactiveCandidateWindow {
		// Occurrences far apart are independent transients, not a
		// confirmation.
		state = inactiveCandidateState{}
	}
	state.count++
	state.lastReason = reason
	state.lastUpdated = now
	shouldMark := state.count >= inactiveConfirmations
	if shouldMark {
		delete(c.inactiveCandidates, symbol)
	} else {
		c.inactiveCandidates[symbol] = state
	}
	c.inactiveMu.Unlock()

	if shouldMark {
		return true, c.markSymbolInactivePostAction(symbol, reason)
	}
	return false, nil
}

func (c *Connector) markSymbolInactivePostAction(symbol, reason string) func() {
	if symbol == "" {
		return nil
	}
	symbol = strings.ToUpper(symbol)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "inactive"
	}

	c.inactiveMu.Lock()
	if c.inactiveSymbols == nil {
		c.inactiveSymbols = make(map[string]inactiveSymbolState)
	}
	if c.inactiveCandidates != nil {
		delete(c.inactiveCandidates, symbol)
	}
	if _, exists := c.inactiveSymbols[symbol]; exists {
		c.inactiveMu.Unlock()
		return nil
	}
	state := inactiveSymbolState{
		reason:   reason,
		markedAt: time.Now(),
	}
	c.inactiveSymbols[symbol] = state
	c.inactiveMu.Unlock()

	post := c.detachSubscription(symbol)
	c.logInfo("Suppressing market data for %s (inactive: %s)", symbol, reason)
	return post
}

func (c *Connector) processSystemNoticeFrom(origin ConnectorSessionBinding, alias reqAliasEntry, note *systemNotification) (postBarrier func()) {
	if note == nil {
		return nil
	}
	func() {
		// The reader holds the publication read side (rlockPublication).
		c.evidenceBarrier.RLock()
		defer c.evidenceBarrier.RUnlock()
		if !c.SessionReceiptCurrent(origin) {
			if note.tickerID > 0 {
				c.notifyOrderErrorLifecycleUnderBarrier(origin, int(note.tickerID), note.code, note.message, note.advancedOrderRejectJSON)
			}
			return
		}
		// Backend-connectivity notices (1100/1101/1102) are session-global
		// and must be tracked on every current-session path, including the
		// historical-collision early returns below: during an outage TWS
		// also answers pending requests with per-reqID code-1100 notices.
		defer func() {
			if post := c.handleBackendConnectivityNotice(origin, note); post != nil {
				postBarrier = joinPostActions(postBarrier, post)
			}
		}()
		// Legacy sessions and already-consumed IDs may still surface delayed broker
		// errors, so active exact-historical ownership wins before any durable order
		// lifecycle callback. New allocations use one monotonic disjoint namespace.
		if note.tickerID > 0 && c.failPendingExactHistoricalRoute(int(note.tickerID), note.code, note.message) {
			c.recordDataFarmNotice(note.code, note.message, note.timestamp)
			return
		}
		if note.tickerID > 0 && c.isKnownBrokerOrderID(int(note.tickerID)) &&
			c.failNoticeCollisionHistorical(int(note.tickerID), note.code, note.message) {
			c.recordDataFarmNotice(note.code, note.message, note.timestamp)
			return
		}
		if note.tickerID > 0 {
			c.notifyOrderErrorLifecycleUnderBarrier(origin, int(note.tickerID), note.code, note.message, note.advancedOrderRejectJSON)
		}
		c.recordDataFarmNotice(note.code, note.message, note.timestamp)
		// msg-204 delivers order errors and request errors through the same id
		// field. When the id names an order this connector owns,
		// notifyOrderErrorLifecycle above owns the notice:
		// request-scoped recovery and inactive-candidate marking must not act
		// on an innocent historical request or live subscription that happens
		// to share the integer.
		if note.tickerID > 0 && c.isKnownBrokerOrderID(int(note.tickerID)) {
			return
		}
		// Request-scoped recovery must run before the alias-based inactive
		// logic below: historical reqIDs never register an alias, so the
		// key lookup's early return would skip them entirely. This is the only
		// live error path on current gateways — TWS API server ≥203 delivers
		// request errors as system notifications (msg 204), not msgErrMsg
		// frames, so handleIBKRErrorFrom/handleErrorMessage never see them
		// (observed 2026-06-11: 779 system notices, zero msgErrMsg errors).
		postBarrier = c.recoverFromSystemNotice(origin, alias, note)

		upperMsg := strings.ToUpper(note.message)
		definitionDead := false
		switch note.code {
		case 200:
			definitionDead = strings.Contains(upperMsg, "NO SECURITY DEFINITION")
		case 162:
			definitionDead = strings.Contains(upperMsg, "NO DATA")
		case 366:
			definitionDead = true
		}
		if !definitionDead {
			return
		}
		// Record the inactive candidate under the connector's own subscription
		// or contract-details key — exactly what the subscribe and resolve
		// paths check before re-requesting. The former alias-derived route key
		// embedded gateway-hydrated localSymbol/tradingClass/primaryExch fields
		// that no check-time key contains, so marks never suppressed anything.
		key := c.resolutionKeyForNotice(int(note.tickerID), alias)
		if key == "" {
			c.logDebug("Ignoring definition error code %d for unowned or derivative request %s (%s): %s", note.code, alias.symbol, alias.localSymbol, note.message)
			return
		}
		_, inactivePost := c.registerInactiveCandidatePostAction(key, note.message)
		postBarrier = joinPostActions(postBarrier, inactivePost)
	}()
	return postBarrier
}

// historicalNoticeOwnsIDCollision is a closed code allowlist, never a broker
// prose classifier. Explicit order-lifecycle codes remain order-owned; these
// codes describe historical/market-data request rejection or validation and
// therefore belong to an already-open historical request on numeric overlap.
func historicalNoticeOwnsIDCollision(code int) bool {
	switch code {
	case 162, 200, 321, 354, 366,
		502, 504, 1100, 1300,
		10089, 10090, 10091, 10186, 10187:
		return true
	default:
		return false
	}
}

func (c *Connector) failNoticeCollisionHistorical(reqID, code int, message string) bool {
	if !historicalNoticeOwnsIDCollision(code) {
		return false
	}
	c.historicalMu.Lock()
	request := c.historicalReqs[reqID]
	requestOwns := request != nil && request.requestOwnsNoticeCollision
	c.historicalMu.Unlock()
	if !requestOwns {
		return false
	}
	return c.failPendingHistorical(reqID, code, message)
}

func (c *Connector) failPendingExactHistoricalRoute(reqID, code int, message string) bool {
	if !historicalNoticeOwnsIDCollision(code) {
		return false
	}
	c.historicalMu.Lock()
	failureCh := c.historicalRouteReqs[reqID]
	if failureCh != nil {
		delete(c.historicalRouteReqs, reqID)
	}
	c.historicalMu.Unlock()
	if failureCh == nil {
		return false
	}
	failureCh <- &HistoricalRequestError{Code: code, Message: message}
	return true
}

// recoverFromSystemNotice drives the request-scoped recovery that the
// legacy msgErrMsg path (handleIBKRError / handleErrorMessage) promised
// but never receives on current gateways:
//
//   - a pending historical request fails immediately instead of burning
//     its timeout and then wire-cancelling a query the server already
//     killed (the recurring error-366 source); the error — including 200
//     "no security definition" — propagates to the caller;
//   - in-flight market-data pollers get the RejectCh fast-abort;
//   - terminal entitlement/definition rejections (200/354) release the
//     rate-limiter slot, mark the exact reqID server-dead so teardown
//     skips the futile wire cancel (the recurring error-300 source), and
//     — for 354 — feed the absence memory so steady pollers stop
//     re-requesting a name with no data entitlement (the recurring
//     354+2129 source);
//   - 10197 keeps its force-delayed side effect and transparently replays
//     the shared request IBKR killed so the first symbol is not lost.
//
// Deliberately NOT ported from handleIBKRError: refreshSubscription's
// blind alternate-routing resubscribe on 200/320/321/354 — re-requesting
// a terminally rejected subscription is exactly the churn loop this
// recovery exists to stop, and recovery-after-the-window is owned by the
// absence TTL.
func (c *Connector) recoverFromSystemNotice(origin ConnectorSessionBinding, alias reqAliasEntry, note *systemNotification) (postBarrier func()) {
	if note.tickerID <= 0 {
		return nil
	}
	reqID := int(note.tickerID)
	code := note.code

	if code == 354 {
		// Whatever the request was, its line warned unless the gap is
		// known; remember it before any requester-specific exit below.
		c.rememberEntitlementGap(c.entitlementGapNoticeKey(reqID, alias))
	}

	if c.failPendingHistorical(reqID, code, note.message) {
		return nil
	}

	// Contract-details requests hold no market-data slot and no subscription,
	// so they exit here rather than falling through to the rejection and
	// slot-release handling below.
	if c.failPendingContractDetails(reqID, code, note.message) {
		return nil
	}

	// A shared request rejected with 10197 gets one transparent replay after
	// the connection enters delayed mode. Keep its RejectCh quiet until that
	// attempt resolves so the original quote/gamma poll can receive the new
	// reqID's delayed ticks. Every other terminal rejection still fast-aborts.
	if code != 10197 && code != 354 {
		c.pushSubscriptionRejection(reqID, code, note.message)
	}

	switch code {
	case 200, 354:
		c.markSubscriptionRejected(reqID)
		if origin.connection != nil {
			origin.connection.releaseMarketDataSlot(reqID)
		}
		if code == 200 && strings.Contains(strings.ToUpper(note.message), "NO SECURITY DEFINITION") {
			if key := c.subscriptionMissKeyForNotice(reqID, alias); key != "" {
				c.recordContractResolutionMiss(key)
			}
		}
	case 10197:
		firstTransition := origin.connection != nil && origin.connection.markCompetingLiveSession(strconv.Itoa(reqID))
		postBarrier = func() {
			var modeErr error
			if firstTransition {
				if err := origin.connection.setMarketDataTypeAtEpoch(3, origin.epoch); err != nil {
					ibkrLogger.Errorf("[cid=%d] Failed to request delayed market data after 10197: %v", origin.connection.config.ClientID, err)
					modeErr = err
				} else {
					ibkrLogger.Warnf("[cid=%d] Forced delayed market data after 10197 (%s)", origin.connection.config.ClientID, note.message)
				}
			}
			if modeErr == nil && c.recoverSharedMarketDataAfter10197(origin, reqID, note.message) {
				return
			}
			// Option/exact-session subscriptions cannot be transparently replayed;
			// their bounded owners retain the retry decision. A failed mode switch
			// takes the same honest unavailable path.
			c.markSubscriptionRejected(reqID)
			if origin.connection != nil {
				origin.connection.releaseMarketDataSlotAtEpoch(reqID, origin.epoch)
			}
			c.pushSubscriptionRejection(reqID, code, note.message)
		}
	}

	if code == 354 {
		c.maybeRememberAbsenceForReqID(reqID, alias, code, note.message)
		if recover := c.prepareDelayedQuoteRecovery(origin, reqID, note.message); recover != nil {
			return recover
		}
		c.pushSubscriptionRejection(reqID, code, note.message)
	}
	return postBarrier
}

// contractDetailsRequest tracks one in-flight reqContractDetails so a system
// notice targeting its reqID can fail it immediately. resolutionKey is the
// inactive-mark key a definition rejection should count against, empty for
// derivative probes whose rejections are routine (option fan-outs request
// strike supersets; FX resolution quotes both pair directions).
type contractDetailsRequest struct {
	resolutionKey string
	fail          chan error
	sentAt        time.Time
	// keepText fails the request with a *ContractDetailsRejection carrying
	// IBKR's code and text; only bond lookups ask for it.
	keepText bool
}

// registerContractDetailsRequest arms reqID for notice-driven failure and
// returns the request plus a release func the caller must defer.
func (c *Connector) registerContractDetailsRequest(reqID int, resolutionKey string) (*contractDetailsRequest, func()) {
	return c.armContractDetailsRequest(reqID, &contractDetailsRequest{resolutionKey: resolutionKey})
}

// registerBondContractDetailsRequest is registerContractDetailsRequest for a
// bond lookup, whose rejection keeps IBKR's code and text for the lookup's
// gap line.
func (c *Connector) registerBondContractDetailsRequest(reqID int) (*contractDetailsRequest, func()) {
	return c.armContractDetailsRequest(reqID, &contractDetailsRequest{keepText: true})
}

func (c *Connector) armContractDetailsRequest(reqID int, req *contractDetailsRequest) (*contractDetailsRequest, func()) {
	req.fail, req.sentAt = make(chan error, 1), time.Now()
	c.contractDetailsMu.Lock()
	c.contractDetailsReqs[reqID] = req
	c.contractDetailsMu.Unlock()
	return req, func() {
		c.contractDetailsMu.Lock()
		delete(c.contractDetailsReqs, reqID)
		c.contractDetailsMu.Unlock()
	}
}

// pendingContractDetailsKey returns the inactive-mark key a definition
// rejection for reqID should count against, or "" when reqID is not a live
// contract-details request or is a derivative probe.
func (c *Connector) pendingContractDetailsKey(reqID int) string {
	c.contractDetailsMu.Lock()
	req, ok := c.contractDetailsReqs[reqID]
	c.contractDetailsMu.Unlock()
	if !ok {
		return ""
	}
	return req.resolutionKey
}

// failPendingContractDetails fails the contract-details request owning reqID,
// if any, so the caller returns on the broker's answer instead of burning its
// full budget and reporting a timeout. Informational codes leave the request
// running, matching failPendingHistorical. Returns true when reqID belonged to
// a pending contract-details request.
func (c *Connector) failPendingContractDetails(reqID, code int, message string) bool {
	if code == 0 || code == -1 || (code >= 2100 && code < 2200) {
		return false
	}
	c.contractDetailsMu.Lock()
	req, ok := c.contractDetailsReqs[reqID]
	c.contractDetailsMu.Unlock()
	if !ok {
		return false
	}
	err := fmt.Errorf("contract details request failed (IBKR %d)", code)
	switch {
	case req.keepText:
		err = &ContractDetailsRejection{Code: code, Message: brokerNoticeLine(message)}
	case code == 200 && strings.Contains(strings.ToUpper(message), "NO SECURITY DEFINITION"):
		err = ErrContractNoDefinition
	}
	select {
	case req.fail <- err:
	default:
	}
	return true
}

// failPendingHistorical fails the historical request owning reqID, if
// any, mirroring handleIBKRError's histPending branch (162 keeps its
// pacing backoff, anything else resets it). Informational codes leave the
// request running. Returns true when reqID belonged to a pending
// historical request.
func (c *Connector) failPendingHistorical(reqID, code int, message string) bool {
	if code == 0 || code == -1 || (code >= 2100 && code < 2200) {
		return false
	}
	c.historicalMu.Lock()
	hr, ok := c.historicalReqs[reqID]
	c.historicalMu.Unlock()
	if !ok {
		return false
	}
	hErr := &HistoricalRequestError{Code: code, Message: message}
	switch code {
	case 162:
		if hErr.Message == "" {
			hErr.Message = "historical data pacing violation"
		}
		hErr.RetryAfter = c.nextHistoricalBackoff(hr.symbol)
	case 321:
		if hErr.Message == "" {
			hErr.Message = "historical data request failed validation"
		}
		c.resetHistoricalBackoff(hr.symbol)
	default:
		c.resetHistoricalBackoff(hr.symbol)
	}
	c.failHistoricalRequest(reqID, hErr)
	return true
}

// markSubscriptionRejected records that the gateway terminally killed
// reqID's subscription server-side. Guarded on sub.ReqID == reqID so a
// notice for a stale reqID can never poison a live replacement
// subscription that reused the key.
func (c *Connector) markSubscriptionRejected(reqID int) {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	key, ok := c.reqIDMap[reqID]
	if !ok {
		return
	}
	if sub, ok := c.subscriptions[key]; ok && sub != nil && sub.ReqID == reqID {
		sub.rejectedReqID = reqID
	}
}

// maybeRememberAbsenceForReqID feeds the market-data absence memory for a
// terminal 354, keyed by the connector's own subscription key (see
// subscriptionKeyForNotice) so the record key is identical to what the
// subscribe paths check. A rejection that is no absence verdict (a farm is
// impaired, or the delayed fallback drew it) forms none. The warned-gap log
// memory is recorded apart from it, for every 354 (recoverFromSystemNotice):
// withholding that record made every later probe of the gap warn again
// (2026-10-07, while an unrelated farm was down).
func (c *Connector) maybeRememberAbsenceForReqID(reqID int, alias reqAliasEntry, code int, message string) {
	key := c.subscriptionMissKeyForNotice(reqID, alias)
	if key == "" {
		return
	}
	c.subMu.RLock()
	sub := c.subscriptions[key]
	delayed := sub != nil && sub.ReqID == reqID && sub.delayedFallback
	c.subMu.RUnlock()
	if !delayed && !c.marketDataFarmImpaired() {
		c.rememberMarketDataAbsence(key, code, message)
	}
}

// subscriptionKeyForNotice resolves the connector-owned subscription key a
// request-scoped notice may act on: reqIDMap[reqID], i.e. exactly what the
// subscribe paths check before re-requesting — bare symbol for
// SubscribeMarketData, route key for SubscribeMarketDataWithContract. Never
// alias.symbol: for option-IV subscriptions that is the underlying and a
// record there would blind the stock. Returns "" when the notice must not
// feed symbol-level memory: reqIDs the connector does not own
// (contract-details probes, snapshots, historical), option reqIDs and
// derivative aliases, and notices arriving while a market-data farm is
// impaired (a bounce-window error is not a verdict on the contract).
func (c *Connector) subscriptionKeyForNotice(reqID int, alias reqAliasEntry) string {
	key := c.subscriptionMissKeyForNotice(reqID, alias)
	if key == "" || c.marketDataFarmImpaired() {
		return ""
	}
	return key
}

// subscriptionMissKeyForNotice resolves the subscription key a code-200
// definition rejection should feed into the definition-miss backoff. Same
// ownership and derivative exclusions as subscriptionKeyForNotice, but
// deliberately without the farm-impairment veto: the backoff is a probe-rate
// bound, not a contract verdict, and the flapping nights that keep farms
// impaired for hours are exactly when an unresolvable route otherwise
// re-requests at full poll rate.
func (c *Connector) subscriptionMissKeyForNotice(reqID int, alias reqAliasEntry) string {
	if reqID <= 0 {
		return ""
	}
	c.subMu.RLock()
	key := c.reqIDMap[reqID]
	c.subMu.RUnlock()
	if key == "" {
		return ""
	}
	c.optMu.RLock()
	_, isOptionReq := c.optReqIDs[reqID]
	c.optMu.RUnlock()
	if isOptionReq {
		return ""
	}
	switch strings.ToUpper(strings.TrimSpace(alias.secType)) {
	case "OPT", "FOP", "WAR", "BAG":
		return ""
	}
	return key
}

// resolutionKeyForNotice returns the inactive-mark key a definition rejection
// for reqID should count against: the subscription key when the connector owns
// a live subscription, otherwise the key of a live contract-details request.
// Contract-details rejections are the only evidence a name that can no longer
// be resolved ever produces — it never reaches a market-data subscription — so
// excluding them left such a name re-probing forever. Both branches keep the
// farm-impaired guard: while any tracked farm is impaired the gateway's
// definition errors are a session verdict, not a contract verdict.
func (c *Connector) resolutionKeyForNotice(reqID int, alias reqAliasEntry) string {
	if key := c.subscriptionKeyForNotice(reqID, alias); key != "" {
		return key
	}
	if reqID <= 0 || c.marketDataFarmImpaired() {
		return ""
	}
	return c.pendingContractDetailsKey(reqID)
}

func (c *Connector) recordDataFarmNotice(code int, message string, asOf time.Time) {
	farm, ok := dataFarmStatusFromNotice(code, message, asOf)
	if !ok {
		return
	}
	c.dataFarmMu.Lock()
	if c.dataFarms == nil {
		c.dataFarms = make(map[string]DataFarmStatus)
	}
	// A farm-level OK says nothing about the TWS<->IBKR link. This used to
	// clear the connectivity mark on ANY ok notice, so a routine 2104
	// ("market data farm connection is OK:usfarm") erased a 1100/2110 break
	// — and because an impaired connectivity row short-circuits every farm
	// type to unavailable in the status surface, that turned a real outage
	// green. Only a connectivity notice writes the connectivity key now,
	// which 1101/1102 already do through the generic path below: they carry
	// type "connectivity" and the same forced "tws-server" name, so the
	// overwrite and its impaired->ok stamp land there.
	key := dataFarmKey(farm.Type, farm.Name)
	prev, had := c.dataFarms[key]
	if had && farmStatusImpaired(prev.Status) && farm.Status == "ok" {
		c.farmRecoveryAt = time.Now()
	}
	if farmStatusImpaired(farm.Status) {
		farm.impairedSince = farm.AsOf
		if had && farmStatusImpaired(prev.Status) {
			if !prev.impairedSince.IsZero() {
				farm.impairedSince = prev.impairedSince
			}
			farm.warned = prev.warned
		}
	}
	c.dataFarms[key] = farm
	c.dataFarmMu.Unlock()
	c.logDataFarmTransition(prev, had, farm)
	c.warnLongDataFarmBreaks(asOf)
}

// FarmTransitionLog lets the connectors one process holds against the same
// TWS (the daemon's primary and bulk lanes, and each lane's successor after
// a reconnect) report a farm transition once. Every lane receives the same
// TWS-wide farm notices, so each line was written once per lane: two lanes
// doubled every break and recovery line on 2026-10-12. Each connector keeps
// its own farm rows; only the log line is shared. The zero value is ready.
//
// Owner instruction (Oliver, in chat, 2026-10-13 09:04 CEST): dependents of
// an owned outage log through the owner.
type FarmTransitionLog struct {
	mu   sync.Mutex
	last map[string]string
}

const (
	farmEventBreak   = "break"
	farmEventLong    = "long"
	farmEventRecover = "recover"
)

// claim reports whether this connector is the first to report event for the
// farm key since its last transition. A break is already told while the farm
// is reported broken or long-broken. A nil log claims everything.
func (l *FarmTransitionLog) claim(key, event string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	last := l.last[key]
	if last == event || event == farmEventBreak && last == farmEventLong {
		return false
	}
	if l.last == nil {
		l.last = make(map[string]string)
	}
	l.last[key] = event
	return true
}

// observeOK closes a reported break that recovered without a recovery line:
// a connectivity row cleared by 1101/1102, or a connector that first met the
// farm healthy. The next break is a new transition.
func (l *FarmTransitionLog) observeOK(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if last := l.last[key]; last == farmEventBreak || last == farmEventLong {
		delete(l.last, key)
	}
}

// SetFarmTransitionLog shares farm transition lines with the process's other
// connectors to the same TWS. Call before Start; nil logs every transition.
func (c *Connector) SetFarmTransitionLog(l *FarmTransitionLog) {
	c.farmLog.Store(l)
}

// warnLongDataFarmBreaks gives each break that has outlived
// dataFarmBreakAttention its one WARN. Farm notices arrive on every flap of
// any farm and the scheduled-mode worker calls it each minute, so a lone
// long break is noticed within a minute in scheduled mode and on the next
// notice otherwise; status carries the live state in between.
func (c *Connector) warnLongDataFarmBreaks(now time.Time) {
	var long []DataFarmStatus
	c.dataFarmMu.Lock()
	for key, farm := range c.dataFarms {
		if farm.Type == "connectivity" || farm.warned || !farmStatusImpaired(farm.Status) {
			continue
		}
		since := farm.impairedSince
		if since.IsZero() {
			since = farm.AsOf
		}
		if now.Sub(since) < dataFarmBreakAttention {
			continue
		}
		farm.warned = true
		c.dataFarms[key] = farm
		long = append(long, farm)
	}
	c.dataFarmMu.Unlock()
	for _, farm := range long {
		if !c.farmLog.Load().claim(dataFarmKey(farm.Type, farm.Name), farmEventLong) {
			continue
		}
		since := farm.impairedSince
		if since.IsZero() {
			since = farm.AsOf
		}
		c.logWarn("[cid=%d] IBKR %s has been %s for %s (code %d); requests it serves keep waiting", c.preferredClientID(), dataFarmLabel(farm), farm.Status, now.Sub(since).Round(time.Second), farm.Code)
	}
}

func (c *Connector) preferredClientID() int {
	if c.config != nil {
		return c.config.PreferredClientID
	}
	return 0
}

func dataFarmLabel(farm DataFarmStatus) string {
	return strings.ReplaceAll(farm.Type, "_", " ") + " data farm " + farm.Name
}

// logDataFarmTransition records farm breaks and recoveries at INFO, and warns
// once for the recovery of a break that lasted dataFarmBreakAttention (or had
// already warned for lasting it). Short flaps during IBKR's maintenance
// windows therefore leave no WARN; a farm that stops answering still leaves
// one WARN while broken (warnLongDataFarmBreaks) and one with the duration
// when it recovers. 1100/1101/1102 warn through the backend link tracker;
// 2110 is the one connectivity break that did not. A shared
// FarmTransitionLog writes each transition once across the process's lanes.
func (c *Connector) logDataFarmTransition(prev DataFarmStatus, had bool, farm DataFarmStatus) {
	wasImpaired := had && farmStatusImpaired(prev.Status)
	label := dataFarmLabel(farm)
	cid := c.preferredClientID()
	shared := c.farmLog.Load()
	key := dataFarmKey(farm.Type, farm.Name)
	switch {
	case farm.Type == "connectivity":
		if farm.Code == 2110 && !wasImpaired && shared.claim(key, farmEventBreak) {
			c.logWarn("[cid=%d] TWS reports its connection to IBKR broken (code 2110)", cid)
		} else if !farmStatusImpaired(farm.Status) {
			shared.observeOK(key)
		}
	case farmStatusImpaired(farm.Status) && !wasImpaired:
		if !shared.claim(key, farmEventBreak) {
			return
		}
		c.logInfo("[cid=%d] IBKR %s is %s (code %d); requests it serves wait until it recovers", cid, label, farm.Status, farm.Code)
	case wasImpaired && !farmStatusImpaired(farm.Status):
		if !shared.claim(key, farmEventRecover) {
			return
		}
		since := prev.impairedSince
		if since.IsZero() {
			since = prev.AsOf
		}
		outage := farm.AsOf.Sub(since)
		if prev.warned || outage >= dataFarmBreakAttention {
			c.logWarn("[cid=%d] IBKR %s recovered (%s, code %d) after %s", cid, label, farm.Status, farm.Code, outage.Round(time.Second))
		} else {
			c.logInfo("[cid=%d] IBKR %s recovered (%s, code %d) after %s", cid, label, farm.Status, farm.Code, outage.Round(time.Second))
		}
	case !farmStatusImpaired(farm.Status):
		shared.observeOK(key)
	}
}

func dataFarmStatusFromNotice(code int, message string, asOf time.Time) (DataFarmStatus, bool) {
	farmType, ok := dataFarmTypeForCode(code, message)
	if !ok {
		return DataFarmStatus{}, false
	}
	status := dataFarmStatusForCode(code)
	if status == "" {
		return DataFarmStatus{}, false
	}
	name := dataFarmNameFromMessage(message)
	// Connectivity notices name the TWS<->IBKR link, never a farm. 1102's
	// trailing "All data farms are connected: a; b; ..." would otherwise
	// become the name and mint a key that 1100's broken mark never matches.
	if farmType == "connectivity" {
		name = "tws-server"
	} else if name == "" {
		switch farmType {
		case "security_definition":
			name = "secdef"
		default:
			name = farmType
		}
	}
	if asOf.IsZero() {
		asOf = time.Now()
	}
	return DataFarmStatus{
		Name:    name,
		Type:    farmType,
		Status:  status,
		Code:    code,
		Message: message,
		AsOf:    asOf,
	}, true
}

func dataFarmTypeForCode(code int, message string) (string, bool) {
	switch code {
	case 2103, 2104, 2108, 2119:
		return "market", true
	case 2105, 2106, 2107:
		return "historical", true
	case 2157, 2158:
		return "security_definition", true
	case 1100, 1101, 1102, 2110:
		// 1100/1101/1102 word the link as "between IBKR and Trader
		// Workstation", so the "connectivity between tws" fallback below
		// (2110's wording) never matches them; they must be code-mapped.
		// Observed 2026-07-29 16:24:17: an untracked 1100 arrived 1ms
		// before TWS flushed queued code=200 answers for pending
		// resubscriptions, and IWM/TLT/QQQ were marked inactive with the
		// per-farm break notices still 4s away.
		return "connectivity", true
	}
	msg := strings.ToLower(message)
	switch {
	case strings.Contains(msg, "hmds") || strings.Contains(msg, "historical data farm"):
		return "historical", true
	case strings.Contains(msg, "sec-def") || strings.Contains(msg, "security definition data farm"):
		return "security_definition", true
	case strings.Contains(msg, "market data farm"):
		return "market", true
	case strings.Contains(msg, "connectivity between tws"):
		return "connectivity", true
	default:
		return "", false
	}
}

func dataFarmStatusForCode(code int) string {
	switch code {
	case 1101, 1102, 2104, 2106, 2119, 2158:
		return "ok"
	case 2107, 2108:
		return "inactive"
	case 2103, 2105, 2157:
		return "disconnected"
	case 1100, 2110:
		return "broken"
	default:
		return ""
	}
}

func dataFarmNameFromMessage(message string) string {
	if idx := strings.LastIndex(message, ":"); idx >= 0 && idx+1 < len(message) {
		name := strings.TrimSpace(message[idx+1:])
		name = strings.Trim(name, ".")
		return name
	}
	return ""
}

func dataFarmKey(farmType, name string) string {
	return strings.ToLower(strings.TrimSpace(farmType)) + "\x00" + strings.ToLower(strings.TrimSpace(name))
}

// mdReplaySpec captures the exact wire-request shape of a shared market-data
// subscription. symbol=="" selects the routed-contract form; a non-empty
// primaryExch selects the primary-exchange form of the bare-symbol request.
type mdReplaySpec struct {
	contract     Contract
	genericTicks string
	symbol       string
	primaryExch  string
}

type mdReplayEntry struct {
	key      string
	sub      *Subscription
	oldReqID int
	spec     mdReplaySpec
}

// handleBackendConnectivityNotice tracks the TWS<->IBKR backend link.
// 1100: link lost — refuse new order transmissions until a restore notice.
// 1102: restored with server-side state maintained — nothing to replay.
// 1101: restored with subscriptions LOST server-side — the gateway will never
// resume ticking the old request IDs, so the post action replays every live
// shared market-data subscription and force-rebuilds the account-updates and
// daily-P&L streams.
func (c *Connector) handleBackendConnectivityNotice(origin ConnectorSessionBinding, note *systemNotification) func() {
	switch note.code {
	case 1100:
		c.setBackendConnectivityDown(true, note.timestamp)
		return nil
	case 1102:
		c.recordBackendConnectivity(false, note.timestamp, note.code)
		return nil
	case 1101:
		c.recordBackendConnectivity(false, note.timestamp, note.code)
		return func() { go c.recoverFromBackendDataLoss(origin) }
	default:
		return nil
	}
}

func (c *Connector) setBackendConnectivityDown(down bool, at time.Time) {
	c.recordBackendConnectivity(down, at, 0)
}

func (c *Connector) recordBackendConnectivity(down bool, at time.Time, restoreCode int) {
	defer c.display.notify()
	if at.IsZero() {
		at = time.Now()
	}
	c.backendConnMu.Lock()
	changed := c.backendConnDown != down
	if !changed {
		// A repeated notice is the same episode; keep the transition instant
		// so a later restore pairs against the episode's true start.
		c.backendConnMu.Unlock()
		return
	}
	gap := c.epGap
	if gap <= 0 {
		gap = backendEpisodeGap
	}
	if down {
		c.backendConnLosses++
		inWindow := maintenanceWindowsContain(c.maintWindows, at)
		if inWindow {
			c.backendConnLossesInWindow++
		}
		sessionOpen := c.backendSessionOpen != nil && c.backendSessionOpen(at)
		c.epGen++
		if c.epTimer != nil {
			c.epTimer.Stop()
			c.epTimer = nil
		}
		newEpisode := !c.epActive
		if newEpisode {
			c.epActive = true
			c.backendEpisodeWarned = false
			c.epStart = at
			c.epLosses = 0
			c.epLossesInWindow = 0
			c.epLongest = 0
		}
		c.epLosses++
		if inWindow {
			c.epLossesInWindow++
		}
		episodeLosses := c.epLosses
		quiet := c.backendLogRequired != nil && !c.backendLogRequired(at, at)
		if c.backendLogRequired != nil {
			sessionOpen = !quiet
		}
		c.backendLossWarned = !quiet && (sessionOpen || newEpisode)
		c.backendEpisodeWarned = c.backendEpisodeWarned || c.backendLossWarned
		c.backendConnDown = true
		c.backendConnAt = at
		c.backendConnMu.Unlock()

		suffix := ""
		if inWindow {
			suffix += " (inside IBKR maintenance window)"
		}
		msg := "TWS lost connectivity to the IBKR backend (code 1100); waiting for a 1101/1102 restore notice" + suffix
		switch {
		case quiet:
			c.logInfo("%s — outside configured gateway duty windows", msg)
		case sessionOpen:
			// A loss with the session open is an order-transmission hole —
			// always loud, even mid-episode.
			c.logWarn("%s — during open trading session", msg)
		case newEpisode:
			c.logWarn("%s", msg)
		default:
			c.logInfo("%s (episode loss %d)", msg, episodeLosses)
		}
		return
	}

	outageStart := c.backendConnAt
	var outage time.Duration
	if !c.backendConnAt.IsZero() {
		outage = max(at.Sub(c.backendConnAt), 0)
		c.backendConnLastOutage = outage
		c.backendConnLongestOutage = max(c.backendConnLongestOutage, outage)
		c.epLongest = max(c.epLongest, outage)
	}
	losses := c.backendConnLosses
	firstOfEpisode := c.epActive && c.epLosses == 1
	lossWarned := c.backendLossWarned
	required := c.backendLogRequired == nil || c.backendLogRequired(outageStart, at)
	if required {
		c.backendEpisodeWarned = c.backendEpisodeWarned || outage > backendOutageAttention || firstOfEpisode
	}
	c.backendConnDown = false
	c.backendConnAt = at
	c.epLastRestore = at
	if c.epActive {
		gen := c.epGen
		c.epTimer = time.AfterFunc(gap, func() { c.finalizeBackendEpisode(gen) })
	}
	c.backendConnMu.Unlock()

	// Cancel echoes drawn by requests the dead link never registered were
	// kept at debug; account for them once, on the bookend.
	echoes := ""
	if c.conn != nil {
		if n := c.conn.takeSuppressedCancelEchoes(); n > 0 {
			echoes = fmt.Sprintf("; %d cancel echoes (code 300) kept in debug logs", n)
		}
		if n := c.conn.takeSuppressedDefinitionMisses(); n > 0 {
			echoes += fmt.Sprintf("; %d definition misses (code 200) kept in debug logs", n)
		}
	}
	switch {
	case !lossWarned && !required:
		c.logInfo("TWS restored connectivity to the IBKR backend after %s (loss %d this session, restore_code=%d) — outside configured gateway duty windows%s", outage.Round(time.Second), losses, restoreCode, echoes)
	case outage > backendOutageAttention:
		// A blip heals in seconds; anything past the threshold was a real
		// hole in availability and stays loud regardless of episode state.
		c.logWarn("TWS restored connectivity to the IBKR backend after %s (loss %d this session, restore_code=%d) — outage exceeded %s%s", outage.Round(time.Second), losses, restoreCode, backendOutageAttention, echoes)
	case firstOfEpisode || lossWarned:
		// WARN, not INFO: this pairs the episode's opening loss warning and
		// must survive the warn default log level.
		c.logWarn("TWS restored connectivity to the IBKR backend after %s (loss %d this session, restore_code=%d)%s", outage.Round(time.Second), losses, restoreCode, echoes)
	default:
		c.logInfo("TWS restored connectivity to the IBKR backend after %s (loss %d this session, restore_code=%d)%s", outage.Round(time.Second), losses, restoreCode, echoes)
	}
}

// BackendLinkReport summarizes the TWS-to-IBKR upstream link: the live latch
// plus loss/outage counters accumulated since the connector started.
// LossesInMaintenance counts the subset of Losses that began inside a
// configured broker maintenance window — expected, not incident evidence.
type BackendLinkReport struct {
	Down bool
	// Broken is Down, or the 2110 connectivity break TWS reports to a socket
	// that connects while its own link to IBKR is already lost: the latch
	// starts up on every new session and only a 1100 sets it.
	Broken              bool
	ChangedAt           time.Time
	Losses              int
	LossesInMaintenance int
	LastOutage          time.Duration
	LongestOutage       time.Duration
}

// BackendLink returns the current upstream-link latch and its session-scoped
// flap counters.
func (c *Connector) BackendLink() BackendLinkReport {
	if c == nil {
		return BackendLinkReport{}
	}
	c.backendConnMu.Lock()
	report := BackendLinkReport{
		Down:                c.backendConnDown,
		ChangedAt:           c.backendConnAt,
		Losses:              c.backendConnLosses,
		LossesInMaintenance: c.backendConnLossesInWindow,
		LastOutage:          c.backendConnLastOutage,
		LongestOutage:       c.backendConnLongestOutage,
	}
	c.backendConnMu.Unlock()
	report.Broken = report.Down || c.backendLinkBroken()
	return report
}

func (c *Connector) backendConnectivityDown() (bool, time.Time) {
	c.backendConnMu.Lock()
	defer c.backendConnMu.Unlock()
	return c.backendConnDown, c.backendConnAt
}

// recoverFromBackendDataLoss is the 1101 post action. Exact-session
// subscriptions (SessionEpoch != 0) are excluded: they are short-lived
// broker-write evidence bound to one request, and their owners fail and
// retry themselves. Runs off the read loop; the in-flight guard makes a
// duplicate 1101 a no-op instead of a double replay.
func (c *Connector) recoverFromBackendDataLoss(origin ConnectorSessionBinding) {
	if !c.SessionCurrent(origin) {
		return
	}
	if !c.mdReplayInFlight.CompareAndSwap(false, true) {
		c.logDebug("1101 subscription replay already in flight; skipping duplicate")
		return
	}
	defer c.mdReplayInFlight.Store(false)
	replayed, dropped := c.replayMarketDataSubscriptions(origin)
	if replayed > 0 || dropped > 0 {
		c.logInfo("Replayed %d market-data subscriptions after 1101 data loss (%d dropped for demand re-subscribe)", replayed, dropped)
	}
	if !c.SessionCurrent(origin) {
		return
	}
	c.acctUpdatesMu.Lock()
	hadAcctStream := !c.acctUpdatesLastAt.IsZero()
	c.acctUpdatesMu.Unlock()
	if hadAcctStream {
		_ = c.resubscribeAccountUpdatesForSession(origin)
	}
	c.forceResubscribeDailyPnLForSession(origin)
}

func (c *Connector) replayMarketDataSubscriptions(origin ConnectorSessionBinding) (replayed, dropped int) {
	var entries []mdReplayEntry
	c.subMu.RLock()
	for key, sub := range c.subscriptions {
		if sub == nil || sub.SessionEpoch != 0 || sub.ReqID == 0 || sub.replaySpec == nil {
			continue
		}
		if sub.rejectedReqID == sub.ReqID {
			// The gateway already tore this ticker down terminally; the
			// demand paths own any retry decision.
			continue
		}
		entries = append(entries, mdReplayEntry{key: key, sub: sub, oldReqID: sub.ReqID, spec: *sub.replaySpec})
	}
	c.subMu.RUnlock()

	for _, e := range entries {
		if origin.connection == nil || !c.SessionCurrent(origin) {
			// Socket bounced mid-replay; the successor session rebuilds
			// everything from scratch via invalidateUnstampedConnectorObservations.
			return replayed, dropped
		}
		// The backend has already dropped this ticker. Reuse the common replay
		// path, retaining delayed mode and its observation clocks when applicable.
		c.subMu.Lock()
		if c.subscriptions[e.key] != e.sub || e.sub.ReqID != e.oldReqID {
			c.subMu.Unlock()
			continue
		}
		e.sub.rejectedReqID = e.oldReqID
		mode := 0
		if e.sub.delayedFallback {
			mode = 4
		}
		c.subMu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := c.replaceSharedQuote(ctx, origin, e.key, e.sub, e.oldReqID, mode)
		cancel()
		if err != nil {
			c.removeSharedQuoteRequest(e.key, e.sub, e.oldReqID)
			dropped++
			c.logWarn("Failed to replay market data for %s after 1101 (%v); dropped for demand re-subscribe", e.key, err)
			continue
		}

		replayed++
	}
	return replayed, dropped
}

// recoverSharedMarketDataAfter10197 replays the one shared subscription that
// triggered IBKR's competing-session transition. Error 10197 kills the
// original reqID, while reqMarketDataType(3) applies only to later requests;
// without this replay the first symbol stays empty and only subsequent symbols
// receive delayed ticks. The existing RejectCh stays attached so an in-flight
// quote or gamma poll continues across the new reqID instead of fast-aborting.
//
// The boolean reports ownership of a replayable shared subscription. Once true,
// this method always completes the old request's lifecycle: success adopts the
// replacement, while failure signals the original poller with typed 10197.
func (c *Connector) recoverSharedMarketDataAfter10197(origin ConnectorSessionBinding, reqID int, message string) bool {
	entry, ok := c.sharedMarketDataReplayEntry(reqID)
	if !ok {
		return false
	}

	// The gateway has already killed oldReqID. Release its slot before
	// acquiring the replacement, and stamp it server-dead so a concurrent
	// teardown never sends the futile cancel that would draw error 300.
	c.markSubscriptionRejected(entry.oldReqID)
	if origin.connection != nil {
		origin.connection.releaseMarketDataSlotAtEpoch(entry.oldReqID, origin.epoch)
	}

	contract, genericTicks, err := marketDataReplayRequest(entry.spec)
	if err != nil || origin.connection == nil || !c.SessionCurrent(origin) {
		c.pushSubscriptionRejection(entry.oldReqID, 10197, message)
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	adopted := false
	newReqID, requestErr := origin.connection.requestSharedMarketDataWithContractForEpoch(
		ctx, contract, genericTicks, origin.epoch,
		func(newReqID int) func() {
			c.subMu.Lock()
			current := c.subscriptions[entry.key]
			if current == entry.sub && current.ReqID == entry.oldReqID {
				delete(c.reqIDMap, entry.oldReqID)
				c.reqIDMap[newReqID] = entry.key
				resetSubscriptionObservations(current)
				current.ReqID = newReqID
				current.LastTime = time.Now()
				adopted = true
			}
			c.subMu.Unlock()

			return func() {
				if !adopted {
					return
				}
				c.subMu.Lock()
				current := c.subscriptions[entry.key]
				if current == entry.sub && current.ReqID == newReqID {
					delete(c.reqIDMap, newReqID)
					c.reqIDMap[entry.oldReqID] = entry.key
					current.ReqID = entry.oldReqID
					current.rejectedReqID = entry.oldReqID
				}
				c.subMu.Unlock()
			}
		},
	)
	if requestErr == nil && newReqID != 0 && adopted {
		c.logInfo("Replayed market data for %s under delayed mode after IBKR 10197", entry.key)
		return true
	}
	if requestErr == nil && newReqID != 0 {
		// The replacement was not adopted, so no record names it: a cancel
		// that fails here stays owed.
		_ = origin.connection.releaseMarketDataLineForEpoch(context.Background(), newReqID, origin.epoch)
	}
	c.pushSubscriptionRejection(entry.oldReqID, 10197, message)
	c.logWarn("Failed to replay market data for %s after IBKR 10197; leaving it unavailable", entry.key)
	return true
}

func (c *Connector) sharedMarketDataReplayEntry(reqID int) (mdReplayEntry, bool) {
	if reqID <= 0 {
		return mdReplayEntry{}, false
	}
	c.subMu.Lock()
	defer c.subMu.Unlock()
	key := c.reqIDMap[reqID]
	sub := c.subscriptions[key]
	if key == "" || sub == nil || sub.ReqID != reqID || sub.SessionEpoch != 0 || sub.replaySpec == nil || sub.replayedAfter10197 {
		return mdReplayEntry{}, false
	}
	sub.replayedAfter10197 = true
	return mdReplayEntry{key: key, sub: sub, oldReqID: reqID, spec: *sub.replaySpec}, true
}

func marketDataReplayRequest(spec mdReplaySpec) (Contract, string, error) {
	if spec.symbol == "" {
		if strings.TrimSpace(spec.contract.Symbol) == "" {
			return Contract{}, "", errors.New("market-data replay contract has no symbol")
		}
		genericTicks := spec.genericTicks
		if genericTicks == "" && !isBondMarketDataContract(spec.contract) {
			genericTicks = sharedGenericTicks
		}
		return spec.contract, genericTicks, nil
	}

	symbol := strings.ToUpper(strings.TrimSpace(spec.symbol))
	if symbol == "" {
		return Contract{}, "", errors.New("market-data replay symbol is empty")
	}
	secType, exchange, currency, primaryExchange := classifySymbol(symbol)
	if spec.primaryExch != "" {
		primaryExchange = spec.primaryExch
	}
	localSymbol, tradingClass := contractDisplayHints(symbol, secType)
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	contract := Contract{
		Symbol: wireSymbol, SecType: secType, Exchange: exchange,
		PrimaryExch: primaryExchange, Currency: currency,
		LocalSymbol: localSymbol, TradingClass: tradingClass,
	}
	if contract.SecType == "STK" && spec.primaryExch == "" {
		contract.PrimaryExch = ""
	}
	return contract, sharedGenericTicks, nil
}

type retiredMarketDataSubscription struct {
	connection *Connection
	epoch      uint64
	reqID      int
	cancel     bool
}

func (retired retiredMarketDataSubscription) run() {
	if retired.connection == nil || retired.reqID <= 0 {
		return
	}
	if retired.cancel {
		// Epoch-bound cancellation either writes on the originating socket or
		// returns a definite stale refusal. It always releases only that epoch's
		// slot, never a successor's reused reqID. The record is already
		// dropped, so a cancel that fails stays owed.
		_ = retired.connection.releaseMarketDataLineForEpoch(context.Background(), retired.reqID, retired.epoch)
		return
	}
	retired.connection.releaseMarketDataSlotAtEpoch(retired.reqID, retired.epoch)
}

func (c *Connector) detachSubscription(symbol string) func() {
	if symbol == "" {
		return nil
	}
	upper := strings.ToUpper(symbol)

	// Lift the cancel target under the lock and return the cancel as a post
	// action that runs after release — that path goes through the rate
	// limiter (up to 30 s) and the connection's transport lock, neither of
	// which should run while subMu is held: every other subscription reader
	// (the tick handlers, MarketDataSnapshot) blocks on subMu.
	c.subMu.Lock()
	var cancelReqID, releaseReqID int
	var subscriptionEpoch uint64
	if sub, ok := c.subscriptions[upper]; ok {
		subscriptionEpoch = sub.SessionEpoch
		// Same wire-cancel exception as UnsubscribeMarketData: a reqID
		// the gateway already reported dead only draws error 300 on
		// cancel — release its slot instead (idempotent).
		if wireCancelNeeded(sub) {
			cancelReqID = sub.ReqID
		} else {
			releaseReqID = sub.ReqID
		}
		if sub.liveRetryTimer != nil {
			sub.liveRetryTimer.Stop()
		}
		delete(c.subscriptions, upper)
	}
	for reqID, sym := range c.reqIDMap {
		if strings.EqualFold(sym, upper) {
			delete(c.reqIDMap, reqID)
		}
	}
	conn := c.conn
	epoch := uint64(0)
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	if subscriptionEpoch != 0 {
		epoch = subscriptionEpoch
	}
	c.subMu.Unlock()

	c.optMu.Lock()
	for reqID, sym := range c.optReqIDs {
		if strings.EqualFold(sym, upper) {
			delete(c.optReqIDs, reqID)
		}
	}
	c.optMu.Unlock()

	retired := retiredMarketDataSubscription{connection: conn, epoch: epoch}
	switch {
	case cancelReqID != 0:
		retired.reqID, retired.cancel = cancelReqID, true
	case releaseReqID != 0:
		retired.reqID = releaseReqID
	default:
		return nil
	}
	return retired.run
}

// SetMarketDataType requests the market-data mode for subsequent requests:
// 1=live, 2=frozen, 3=delayed, and 4=delayed-frozen. A live request is reduced
// to delayed mode when the connection has detected a competing live session.
// It returns an error when no broker connection is active or the write fails.
func (c *Connector) SetMarketDataType(dataType int) error {
	if c == nil {
		return fmt.Errorf("IBKR connector not available")
	}
	c.marketDataModeMu.Lock()
	defer c.marketDataModeMu.Unlock()
	return c.setMarketDataType(dataType)
}

func (c *Connector) setMarketDataType(dataType int) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !conn.IsConnected() {
		return fmt.Errorf("IBKR connection not available")
	}
	if dataType == 1 && conn.HasCompetingLiveSession() {
		connectorLogger.Warnf("%s: Live market data blocked by competing session; forcing delayed mode", c.name)
		dataType = 3
	}
	return conn.SetMarketDataType(dataType)
}

// BeginDelayedMarketDataFallback temporarily changes subsequent market-data
// requests to IBKR delayed mode and force-refreshes symbol's rejected shared
// subscription. It is intentionally narrow: callers must have already
// observed a typed entitlement rejection and must release the returned lease
// after the bounded retry. Entitlement observations remain in-memory only.
//
// IBKR returns live data even when type 3 was requested if the account is
// entitled to it. Otherwise it returns delayed ticks and names them through
// the per-request marketDataType notice. The lease restores the daemon's
// frozen-aware type-2 default unless this exact connection has since reported
// a competing live session, in which case delayed mode remains binding.
func (c *Connector) BeginDelayedMarketDataFallback(ctx context.Context, symbol string) (func(), error) {
	if c == nil {
		return nil, fmt.Errorf("IBKR connector not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, fmt.Errorf("market-data fallback symbol is required")
	}

	conn, release, err := c.beginDelayedMarketDataMode(ctx)
	if err != nil {
		return nil, err
	}

	// Code 354 is a verdict on the rejected request, not on the delayed
	// request we are about to make. Rearm only that typed absence; every other
	// remembered symbol and every non-354 cause stays untouched.
	var rearmedAbsence *marketDataAbsence
	c.absenceMu.Lock()
	if absent, ok := c.mktDataAbsent[symbol]; ok && absent.code == 354 {
		copy := absent
		rearmedAbsence = &copy
		delete(c.mktDataAbsent, symbol)
	}
	c.absenceMu.Unlock()
	restoreRearmedAbsence := func() {
		if rearmedAbsence == nil {
			return
		}
		c.absenceMu.Lock()
		if _, replaced := c.mktDataAbsent[symbol]; !replaced {
			c.mktDataAbsent[symbol] = *rearmedAbsence
		}
		c.absenceMu.Unlock()
	}

	if _, err := c.ensureMarketDataSubscription(ctx, symbol, nil, 0, true); err != nil {
		restoreRearmedAbsence()
		release()
		return nil, fmt.Errorf("refresh %s under delayed market data: %w", symbol, err)
	}
	c.mu.RLock()
	current := c.conn
	c.mu.RUnlock()
	if current != conn {
		restoreRearmedAbsence()
		release()
		return nil, fmt.Errorf("IBKR connection changed during delayed market-data fallback")
	}
	return release, nil
}

// beginDelayedMarketDataMode switches the connection to IBKR delayed mode
// (type 3) for subsequent requests and holds the mode lock until release,
// which restores the frozen-aware default unless a competing live session
// has since been reported. The connection it switched is returned so the
// caller can notice a reconnect under the lease.
func (c *Connector) beginDelayedMarketDataMode(ctx context.Context) (*Connection, func(), error) {
	if err := c.lockMarketDataMode(ctx); err != nil {
		return nil, nil, err
	}
	c.mu.RLock()
	conn := c.conn
	ready := c.ready
	c.mu.RUnlock()
	if !ready || conn == nil || !conn.IsConnected() {
		c.marketDataModeMu.Unlock()
		return nil, nil, fmt.Errorf("IBKR connection not available")
	}
	if err := conn.SetMarketDataType(3); err != nil {
		c.marketDataModeMu.Unlock()
		return nil, nil, fmt.Errorf("request delayed market data: %w", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.mu.RLock()
			current := c.conn
			c.mu.RUnlock()
			if current == conn {
				if err := conn.restoreFrozenMarketDataTypeUnlessCompeting(); err != nil {
					connectorLogger.Warnf("%s: Failed to restore frozen-aware market data after delayed fallback: %v", c.name, err)
				}
			}
			c.marketDataModeMu.Unlock()
		})
	}
	return conn, release, nil
}

// BeginDelayedHistoricalData puts the connection in IBKR delayed mode for a
// history read the broker refused for want of a market data permission: in
// delayed mode IBKR serves an exchange's bars to an account without its
// subscription, and a daily close is the same bar twenty minutes later. The
// caller reads under the lease and releases it; no quote subscription is
// touched (owner, 2026-10-31: no Xetra subscription, the trend fund's line
// reads delayed).
func (c *Connector) BeginDelayedHistoricalData(ctx context.Context) (func(), error) {
	if c == nil {
		return nil, fmt.Errorf("IBKR connector not available")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, release, err := c.beginDelayedMarketDataMode(ctx)
	return release, err
}

func (c *Connector) lockMarketDataMode(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if c.marketDataModeMu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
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

// MarketDataTypeForSymbol returns the latest gateway data-type notice for the
// symbol's active subscription: 1=live, 2=frozen, 3=delayed,
// 4=delayed-frozen, or 0 when the subscription or notice is absent.
func (c *Connector) MarketDataTypeForSymbol(symbol string) int {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub := c.subscriptions[strings.ToUpper(symbol)]
	if sub == nil || sub.ReqID == 0 {
		return 0
	}
	if sub.previousQuote != nil && sub.LastPriceTickAt.IsZero() {
		return sub.previousDataType
	}
	return c.subscriptionDataType(sub)
}

func (c *Connector) subscriptionDataType(sub *Subscription) int {
	notice := 0
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn != nil {
		notice = conn.MarketDataType(sub.ReqID)
	}
	if sub.delayedTicks && notice != 3 && notice != 4 {
		return 3
	}
	return notice
}

// ContractDetailsLite contains the routing, identity, schedule, and price-tick
// fields decoded from a broker contract-details response. Option-specific
// fields such as Expiry, Strike, and Right are empty for non-option contracts.
type ContractDetailsLite struct {
	ValidExchanges string
	MarketRuleIDs  string
	ReqID          int
	Symbol         string
	SecType        string
	Expiry         string
	Strike         float64
	Right          string
	Exchange       string
	PrimaryExch    string
	Currency       string
	ConID          int
	UnderConID     int
	LocalSymbol    string
	TradingClass   string
	Multiplier     int
	Industry       string
	Category       string
	Subcategory    string
	StockType      string
	TimeZoneID     string
	TradingHours   string
	LiquidHours    string
	// MinTick is the venue's minimum price increment for the contract.
	// Zero means the gateway did not report one.
	MinTick float64
	// MinSize and SizeIncrement are the broker's order size rules, 0 when
	// the frame carries none.
	MinSize, SizeIncrement float64
	// PriceMagnifier is the broker's price scale for the contract: 1 for a
	// price in the contract's currency, 100 for a London line quoted in
	// pence. 0 means the broker's frame was not read for it (a row seeded
	// from a position or a cache), so the unit is not known. Nothing scales
	// a price by it; an order path refuses a contract whose value is not 1.
	PriceMagnifier int
}

// ResolvedOrderContract is an unambiguous broker contract-details identity
// captured on one exact Connector session. Contract always has a positive
// ConID; MinTick is zero only when the broker omitted it.
type ResolvedOrderContract struct {
	ValidExchanges string
	MarketRuleIDs  string
	UnderConID     int
	Industry       string
	Category       string
	StockType      string
	Contract       Contract
	MinTick        float64
	TimeZoneID     string
	// TradingHours and LiquidHours are the broker's hours lists in TimeZoneID;
	// Add reads an option class's own close from them.
	TradingHours string
	LiquidHours  string
	// MinSize and SizeIncrement are the broker's order size rules from the
	// contract details, 0 when it sent none (StockLot reads them).
	MinSize, SizeIncrement float64
	// PriceMagnifier is ContractDetailsLite.PriceMagnifier: 1 for a price in
	// the contract's currency, 0 when the broker did not say.
	PriceMagnifier int
}

// StockLot is the whole-share lot a stock order on this contract must use:
// the broker's minimum size and size increment, each 1 where the broker sent
// none or a value that is not a whole number of shares of at least one.
func (r ResolvedOrderContract) StockLot() (minimum, increment int) {
	whole := func(v float64) int {
		if v >= 1 && v == math.Trunc(v) && v <= 1e9 {
			return int(v)
		}
		return 1
	}
	return whole(r.MinSize), whole(r.SizeIncrement)
}

// SessionWindows reads the contract's liquid hours, else its trading hours.
func (r ResolvedOrderContract) SessionWindows() ([]TradingWindow, bool) {
	windows, _, ok := sessionWindows(r.TimeZoneID, r.LiquidHours, r.TradingHours)
	return windows, ok
}

// ResolveOrderContractForSession resolves a symbol/option description to one
// exact positive-ConID identity. Epoch-aware handlers and an epoch-bound
// request prevent a callback from a retired socket completing a new preview.
func (c *Connector) ResolveOrderContractForSession(ctx context.Context, binding ConnectorSessionBinding, contract Contract, timeout time.Duration) (ResolvedOrderContract, error) {
	if c == nil || !c.SessionCurrent(binding) {
		return ResolvedOrderContract{}, fmt.Errorf("broker session changed before contract resolution")
	}
	contract = normalizeMarketDataContract(contract)
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	if contract.SecType == "ETF" {
		// ETF is a daemon/user classification. IBKR contract-details and order
		// wire identity use STK for exchange-traded funds.
		contract.SecType = "STK"
	}
	if contract.Symbol == "" || contract.SecType == "" || contract.Currency == "" {
		return ResolvedOrderContract{}, fmt.Errorf("contract symbol, secType, and currency are required")
	}
	if c.reviewedTerminalContract(contract) {
		return ResolvedOrderContract{}, ErrSymbolInactive
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	resolveCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	details, err := c.orderContractDetails(resolveCtx, binding, contract)
	if errors.Is(err, ErrContractNoDefinition) {
		if onListing, ok := c.orderLookupOnListing(contract); ok {
			details, err = c.orderContractDetails(resolveCtx, binding, onListing)
		}
	}
	if err != nil {
		return ResolvedOrderContract{}, err
	}
	resolved, err := exactOrderContract(contract, details)
	if err != nil {
		return ResolvedOrderContract{}, err
	}
	if !c.SessionCurrent(binding) {
		return ResolvedOrderContract{}, fmt.Errorf("broker session changed during contract resolution")
	}
	return resolved, nil
}

// orderHomeExchanges names where to ask about a symbol in a currency whose
// listings SMART does not reach, when an order has no contract id to ask by. It
// says where to ask and no more: the broker's list of routes decides the route.
var orderHomeExchanges = map[string]string{"HKD": "SEHK", "SGD": "SGX"}

// orderLookupOnListing is the second lookup for a stock order the broker refused
// on SMART: IBKR answers a Hong Kong or Singapore listing on SMART with code 200,
// at the contract details as at the quote. Nothing is asked twice for a listing
// SMART reaches, so those frames stay as they were, and the US dollar stocks
// listingRouteInQuestion leaves out take the broker's refusal as final.
func (c *Connector) orderLookupOnListing(contract Contract) (Contract, bool) {
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	if contract.SecType != "STK" || (exchange != "" && exchange != "SMART") {
		return Contract{}, false
	}
	if contract.ConID > 0 {
		if !c.listingRouteInQuestion(contract) {
			return Contract{}, false
		}
		exact := Contract{ConID: contract.ConID, Symbol: contract.Symbol, SecType: "STK"}
		if primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch)); primary != "" && primary != "SMART" {
			exact.Exchange, exact.Currency = primary, contract.Currency
		}
		return exact, true
	}
	home, ok := orderHomeExchanges[contract.Currency]
	if !ok {
		return Contract{}, false
	}
	contract.Exchange = home
	return contract, true
}

// orderContractDetails sends one contract-details request bound to the session
// and returns the broker's rows.
func (c *Connector) orderContractDetails(resolveCtx context.Context, binding ConnectorSessionBinding, contract Contract) ([]ContractDetailsLite, error) {
	conn := binding.connection
	reqID, err := conn.reserveRequestID(nil)
	if err != nil {
		return nil, err
	}
	defer conn.discardRequestIDReservation(reqID)

	detailsCh := make(chan ContractDetailsLite, 64)
	doneCh := make(chan struct{}, 1)
	overflowCh := make(chan struct{}, 1)
	serverVersion := conn.serverVersion
	dataHandlerID := conn.RegisterHandlerAtEpoch(msgContractData, func(fields []string, receiptEpoch uint64) {
		if receiptEpoch != binding.epoch {
			return
		}
		if detail, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *detail:
			default:
				select {
				case overflowCh <- struct{}{}:
				default:
				}
			}
		}
	})
	endHandlerID := conn.RegisterHandlerAtEpoch(msgContractDataEnd, func(fields []string, receiptEpoch uint64) {
		if receiptEpoch != binding.epoch || len(fields) < 3 {
			return
		}
		id, _ := strconv.Atoi(strings.TrimSpace(fields[2]))
		if id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})
	defer conn.UnregisterHandler(msgContractData, dataHandlerID)
	defer conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
	// A rejection addressed to this reqID ends the wait with the broker's
	// verdict; without it a code 200 burned the whole timeout and came back
	// as a deadline nobody could tell from a slow gateway.
	req, releaseReq := c.registerContractDetailsRequest(reqID, "")
	defer releaseReq()

	if err := conn.sendContractDetailsRequestForEpoch(resolveCtx, contract, reqID, binding.epoch); err != nil {
		return nil, err
	}
	details := make([]ContractDetailsLite, 0, 2)
	for {
		select {
		case detail := <-detailsCh:
			details = append(details, detail)
		case err := <-req.fail:
			return nil, err
		case <-overflowCh:
			return nil, fmt.Errorf("contract details overflow")
		case <-doneCh:
			for {
				select {
				case detail := <-detailsCh:
					details = append(details, detail)
				case <-overflowCh:
					return nil, fmt.Errorf("contract details overflow")
				default:
					return details, nil
				}
			}
		case <-resolveCtx.Done():
			return nil, resolveCtx.Err()
		}
	}
}

func exactOrderContract(request Contract, details []ContractDetailsLite) (ResolvedOrderContract, error) {
	request.Symbol = strings.ToUpper(strings.TrimSpace(request.Symbol))
	request.SecType = strings.ToUpper(strings.TrimSpace(request.SecType))
	request.Currency = strings.ToUpper(strings.TrimSpace(request.Currency))
	request.Exchange = strings.ToUpper(strings.TrimSpace(request.Exchange))
	request.PrimaryExch = strings.ToUpper(strings.TrimSpace(request.PrimaryExch))
	request.LocalSymbol = strings.TrimSpace(request.LocalSymbol)
	request.TradingClass = strings.TrimSpace(request.TradingClass)
	var selected *ContractDetailsLite
	for i := range details {
		detail := details[i]
		detail.Symbol = strings.ToUpper(strings.TrimSpace(detail.Symbol))
		detail.SecType = strings.ToUpper(strings.TrimSpace(detail.SecType))
		detail.Currency = strings.ToUpper(strings.TrimSpace(detail.Currency))
		detail.Exchange = strings.ToUpper(strings.TrimSpace(detail.Exchange))
		detail.PrimaryExch = strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
		detail.LocalSymbol = strings.TrimSpace(detail.LocalSymbol)
		detail.TradingClass = strings.TrimSpace(detail.TradingClass)
		detail.Expiry = strings.TrimSpace(detail.Expiry)
		detail.Right = strings.ToUpper(strings.TrimSpace(detail.Right))
		if detail.ConID <= 0 || detail.Symbol != request.Symbol || detail.Currency != request.Currency ||
			(request.ConID > 0 && detail.ConID != request.ConID) || !orderContractSecTypeMatches(request.SecType, detail.SecType) ||
			!exactOrderContractRouteMatches(request, detail) {
			continue
		}
		if request.SecType == "OPT" && (detail.Expiry != strings.TrimSpace(request.Expiry) || detail.Right != strings.ToUpper(strings.TrimSpace(request.Right)) ||
			!sameResolvedStrike(detail.Strike, request.Strike) || detail.Multiplier <= 0 || (request.Multiplier > 0 && detail.Multiplier != request.Multiplier)) {
			continue
		}
		if request.LocalSymbol != "" && !strings.EqualFold(request.LocalSymbol, detail.LocalSymbol) {
			continue
		}
		if request.TradingClass != "" && !strings.EqualFold(request.TradingClass, detail.TradingClass) {
			continue
		}
		if selected != nil {
			if selected.ConID != detail.ConID || !strings.EqualFold(selected.Exchange, detail.Exchange) ||
				!strings.EqualFold(selected.PrimaryExch, detail.PrimaryExch) || !strings.EqualFold(selected.LocalSymbol, detail.LocalSymbol) ||
				!strings.EqualFold(selected.TradingClass, detail.TradingClass) || selected.UnderConID != detail.UnderConID || selected.Multiplier != detail.Multiplier ||
				selected.PriceMagnifier != detail.PriceMagnifier {
				return ResolvedOrderContract{}, fmt.Errorf("contract details are ambiguous")
			}
			continue
		}
		copy := detail
		selected = &copy
	}
	if selected == nil {
		return ResolvedOrderContract{}, fmt.Errorf("no exact positive-ConID contract match")
	}
	resolved := request
	resolved.ConID = selected.ConID
	// Preserve the caller's execution route. Contract-details Exchange is an
	// identity filter above, not authority to silently reroute a SMART/direct
	// order. Only fill it when the request truly omitted one. The one move is
	// off a route that cannot work, below.
	if resolved.Exchange == "" && selected.Exchange != "" {
		resolved.Exchange = selected.Exchange
	}
	// For options PrimaryExch is an underlying discovery hint and is commonly
	// absent from option details; preserve the requested hint. Stock/ETF
	// listing identity was strictly filtered and can be enriched here.
	if resolved.PrimaryExch == "" && selected.PrimaryExch != "" {
		resolved.PrimaryExch = selected.PrimaryExch
	}
	resolved.SecType = selected.SecType
	if selected.Multiplier > 0 {
		resolved.Multiplier = selected.Multiplier
	}
	if selected.LocalSymbol != "" {
		resolved.LocalSymbol = selected.LocalSymbol
	}
	if selected.TradingClass != "" {
		resolved.TradingClass = selected.TradingClass
	}
	// A stock order on SMART for a listing the broker's own list leaves SMART
	// off could only be refused, so it goes to the listing's exchange. The
	// preview shows that route and the token binds it.
	if route := listingRouteFromDetail(*selected); resolved.SecType == "STK" && strings.EqualFold(resolved.Exchange, "SMART") && route.refusesSMART {
		resolved.Exchange, resolved.PrimaryExch = route.primary, route.primary
	}
	return ResolvedOrderContract{ValidExchanges: selected.ValidExchanges, MarketRuleIDs: selected.MarketRuleIDs, Contract: resolved, UnderConID: selected.UnderConID, MinTick: selected.MinTick, TimeZoneID: selected.TimeZoneID, TradingHours: selected.TradingHours, LiquidHours: selected.LiquidHours, Industry: selected.Industry, Category: selected.Category, StockType: selected.StockType, MinSize: selected.MinSize, SizeIncrement: selected.SizeIncrement, PriceMagnifier: selected.PriceMagnifier}, nil
}

// exactOrderContractRouteMatches applies caller-supplied routing as an
// identity filter. SMART is an order-routing instruction, not a listing, so it
// does not by itself narrow contract-details rows. A concrete exchange or
// primary exchange must match one of the broker's route identity fields; this
// covers both SMART+PrimaryExch and direct-exchange responses. If both caller
// fields are concrete, both constraints must hold.
func exactOrderContractRouteMatches(request Contract, detail ContractDetailsLite) bool {
	reqExchange := strings.ToUpper(strings.TrimSpace(request.Exchange))
	reqPrimary := strings.ToUpper(strings.TrimSpace(request.PrimaryExch))
	detailExchange := strings.ToUpper(strings.TrimSpace(detail.Exchange))
	detailPrimary := strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
	if reqExchange != "" && reqExchange != "SMART" && reqExchange != detailExchange {
		return false
	}
	if orderContractSecTypeMatches("STK", request.SecType) && reqPrimary != "" && reqPrimary != "SMART" && reqPrimary != detailPrimary {
		return false
	}
	return true
}

func orderContractSecTypeMatches(request, broker string) bool {
	request = strings.ToUpper(strings.TrimSpace(request))
	broker = strings.ToUpper(strings.TrimSpace(broker))
	return request == broker || (request == "ETF" && broker == "STK") || (request == "STK" && broker == "ETF")
}

func sameResolvedStrike(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

// ContractDetailsFirst returns the first contract-details row the gateway
// emits for contract. It does not apply option-candidate preference. A timeout
// of zero or less uses five seconds; context cancellation and send or timeout
// failures are returned to the caller.
func (c *Connector) ContractDetailsFirst(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("not connected to IBKR")
	}
	if c.reviewedTerminalContract(contract) {
		return nil, ErrSymbolInactive
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, fmt.Errorf("no active connection")
	}
	return conn.fetchContractDetailFirst(ctx, contract, timeout)
}

func mergeContractDetailsLite(base, incoming ContractDetailsLite) ContractDetailsLite {
	if base.Symbol == "" {
		base.Symbol = incoming.Symbol
	}
	if base.ConID == 0 {
		base.ConID = incoming.ConID
	}
	if base.Exchange == "" && incoming.Exchange != "" {
		base.Exchange = incoming.Exchange
	}
	if base.PrimaryExch == "" && incoming.PrimaryExch != "" {
		base.PrimaryExch = incoming.PrimaryExch
	}
	if base.Currency == "" && incoming.Currency != "" {
		base.Currency = incoming.Currency
	}
	if base.LocalSymbol == "" && incoming.LocalSymbol != "" {
		base.LocalSymbol = incoming.LocalSymbol
	}
	if base.TradingClass == "" && incoming.TradingClass != "" {
		base.TradingClass = incoming.TradingClass
	}
	if base.Industry == "" && incoming.Industry != "" {
		base.Industry = incoming.Industry
	}
	if base.Category == "" && incoming.Category != "" {
		base.Category = incoming.Category
	}
	if base.Subcategory == "" && incoming.Subcategory != "" {
		base.Subcategory = incoming.Subcategory
	}
	if base.StockType == "" && incoming.StockType != "" {
		base.StockType = incoming.StockType
	}
	if base.TimeZoneID == "" && incoming.TimeZoneID != "" {
		base.TimeZoneID = incoming.TimeZoneID
	}
	if base.TradingHours == "" && incoming.TradingHours != "" {
		base.TradingHours = incoming.TradingHours
	}
	if base.LiquidHours == "" && incoming.LiquidHours != "" {
		base.LiquidHours = incoming.LiquidHours
	}
	if base.PriceMagnifier == 0 && incoming.PriceMagnifier > 0 {
		base.PriceMagnifier = incoming.PriceMagnifier
	}
	if base.MinTick == 0 && incoming.MinTick > 0 {
		base.MinTick = incoming.MinTick
	}
	if base.MinSize == 0 && incoming.MinSize > 0 {
		base.MinSize = incoming.MinSize
	}
	if base.SizeIncrement == 0 && incoming.SizeIncrement > 0 {
		base.SizeIncrement = incoming.SizeIncrement
	}
	return base
}

type inactiveSymbolState struct {
	reason   string
	markedAt time.Time
}

type inactiveCandidateState struct {
	count       int
	lastReason  string
	lastUpdated time.Time
}

const contractWarningWindow = 5 * time.Minute

type contractWarningState struct {
	lastEmitted time.Time
	suppressed  int
}

func (c *Connector) coalesceContractWarning(key string, window time.Duration, message string) (string, bool) {
	if window <= 0 {
		window = contractWarningWindow
	}
	now := time.Now()
	if c.contractWarningNow != nil {
		now = c.contractWarningNow()
	}
	c.contractWarningMu.Lock()
	defer c.contractWarningMu.Unlock()
	if c.contractWarningState == nil {
		c.contractWarningState = make(map[string]contractWarningState)
	}
	state := c.contractWarningState[key]
	if !state.lastEmitted.IsZero() && now.Sub(state.lastEmitted) < window {
		state.suppressed++
		c.contractWarningState[key] = state
		return "", false
	}
	if state.suppressed > 0 {
		message += fmt.Sprintf(" (%d identical warnings suppressed)", state.suppressed)
	}
	state.lastEmitted = now
	state.suppressed = 0
	c.contractWarningState[key] = state
	return message, true
}

// MarketDataKeyForContract returns the normalized cache and subscription key
// for an explicitly routed market-data contract. An unrouted stock uses its
// upper-case symbol only when it has no positive ConID; routed or exact
// contracts join symbol, security type, exchange, primary exchange, currency,
// local symbol, and trading class with "|", followed by CONID for exact
// identities. It returns an empty string when Symbol is empty.
func MarketDataKeyForContract(contract Contract) string {
	symbol := strings.ToUpper(strings.TrimSpace(contract.Symbol))
	if symbol == "" {
		return ""
	}
	secType := strings.ToUpper(strings.TrimSpace(contract.SecType))
	if secType == "" {
		secType = "STK"
	}
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	currency := strings.ToUpper(strings.TrimSpace(contract.Currency))
	localSymbol := strings.ToUpper(strings.TrimSpace(contract.LocalSymbol))
	tradingClass := strings.ToUpper(strings.TrimSpace(contract.TradingClass))
	if secType == "STK" &&
		contract.ConID <= 0 &&
		exchange == "" &&
		primary == "" &&
		currency == "" &&
		localSymbol == "" &&
		tradingClass == "" {
		return symbol
	}
	parts := []string{symbol, secType, exchange, primary, currency, localSymbol, tradingClass}
	if contract.ConID > 0 {
		parts = append(parts, "CONID:"+strconv.Itoa(contract.ConID))
	}
	return strings.Join(parts, "|")
}

// DefaultMarketDataKeyForSymbol returns the same normalized route key used by
// the symbol-only subscription path after applying package routing defaults.
// It returns an empty string for a blank symbol.
func DefaultMarketDataKeyForSymbol(symbol string) string {
	upper := strings.ToUpper(strings.TrimSpace(symbol))
	if upper == "" {
		return ""
	}
	secType, exchange, currency, primary := classifySymbol(upper)
	wireSymbol := dualClassWireSymbol(upper)
	if base, _, ok := FxPair(upper); ok {
		wireSymbol = base
	}
	return MarketDataKeyForContract(Contract{
		Symbol:      wireSymbol,
		SecType:     secType,
		Exchange:    exchange,
		PrimaryExch: primary,
		Currency:    currency,
	})
}

func normalizeMarketDataContract(contract Contract) Contract {
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	if contract.SecType == "" {
		contract.SecType = "STK"
	}
	contract.Exchange = strings.ToUpper(strings.TrimSpace(contract.Exchange))
	contract.PrimaryExch = strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	contract.LocalSymbol = strings.TrimSpace(contract.LocalSymbol)
	contract.TradingClass = strings.TrimSpace(contract.TradingClass)
	if contract.Exchange == "" {
		contract.Exchange = "SMART"
	}
	return contract
}

func (c *Connector) applyContractDetail(detail ContractDetailsLite, contract *Contract) bool {
	if detail.Exchange != "" {
		contract.Exchange = detail.Exchange
	}
	if detail.PrimaryExch != "" {
		contract.PrimaryExch = detail.PrimaryExch
	}
	if detail.ConID != 0 {
		contract.ConID = detail.ConID
	}
	if detail.LocalSymbol != "" {
		contract.LocalSymbol = detail.LocalSymbol
	} else if detail.ConID != 0 {
		connectorLogger.Debugf("Contract detail for %s (conID=%d) missing local symbol", detail.Symbol, detail.ConID)
	}
	if detail.TradingClass != "" {
		contract.TradingClass = detail.TradingClass
	}
	return contract.ConID != 0
}

// normalizeEquityRouting settles a resolved stock's route. A listing reached on
// its own exchange moves to SMART, which keeps SMART's data and routing, unless
// the broker's list of routes for it leaves SMART out. IBKR answers a Hong Kong
// or Singapore listing on SMART with code 200, for quotes and history alike,
// while Tokyo and Europe accept it (live, 2026-11-07), so the list decides and
// not a table of exchanges. An empty list means the broker has not been asked:
// a portfolio hint, for one. The route stays as it always was.
func normalizeEquityRouting(contract *Contract, fallbackPrimary, validExchanges string) {
	if contract == nil || contract.SecType != "STK" {
		return
	}

	if contract.PrimaryExch == "" {
		contract.PrimaryExch = fallbackPrimary
	}
	if contract.PrimaryExch == "" && contract.Exchange != "" && !strings.EqualFold(contract.Exchange, "SMART") {
		contract.PrimaryExch = contract.Exchange
	}
	if contract.PrimaryExch != "" && strings.EqualFold(contract.PrimaryExch, "SMART") {
		contract.PrimaryExch = ""
	}
	if contract.PrimaryExch == "" {
		return
	}
	onListing := strings.EqualFold(contract.Exchange, contract.PrimaryExch) || contract.Exchange == ""
	if listingRefusesSMART(validExchanges) {
		if onListing || strings.EqualFold(contract.Exchange, "SMART") {
			contract.Exchange = contract.PrimaryExch
		}
		return
	}
	if onListing {
		contract.Exchange = "SMART"
	}
}

// listingRefusesSMART reports whether the broker's list of routes for a listing
// is known and leaves SMART out.
func listingRefusesSMART(validExchanges string) bool {
	if strings.TrimSpace(validExchanges) == "" {
		return false
	}
	for venue := range strings.SplitSeq(validExchanges, ",") {
		if strings.EqualFold(strings.TrimSpace(venue), "SMART") {
			return false
		}
	}
	return true
}

// cachedDetailCanRoute reports whether a cached identity may settle a read's
// route. A cached row with no list of routes (a portfolio hint) cannot move a
// read off the exchange the caller named: only the broker's answer can, because
// that move draws a code 200 on a listing SMART does not reach.
func cachedDetailCanRoute(detail ContractDetailsLite, requested Contract) bool {
	return detail.ValidExchanges != "" || requested.Exchange == "" || strings.EqualFold(requested.Exchange, "SMART")
}

func (c *Connector) prepareContract(symbol string, fetchTimeout time.Duration, asyncWarm bool) (Contract, bool) {
	start := time.Now()
	upper := strings.ToUpper(symbol)
	secType, exchange, currency, primary := classifySymbol(upper)
	localSymbol, tradingClass := contractDisplayHints(upper, secType)

	// FX pairs split the user-supplied "USD.JPY" into Symbol=USD,
	// Currency=JPY on the wire; the dotted/slash string itself is not a
	// valid IBKR symbol field. Dual-class shares (BRK.B, BF.B) get
	// translated to IBKR's space-form for the same reason — see
	// dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(upper)
	if base, _, ok := FxPair(upper); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primary,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
	}

	if reason, inactive := c.inactiveReason(upper); inactive {
		c.logDebug("Skipping contract hydration for inactive symbol %s (%s)", upper, reason)
		return contract, false
	}

	var hasDetail bool
	validExchanges := ""

	c.contractMu.RLock()
	if detail, ok := c.contractCache[upper]; ok {
		hasDetail = c.applyContractDetail(detail, &contract)
		validExchanges = detail.ValidExchanges
	}
	c.contractMu.RUnlock()

	if !hasDetail && fetchTimeout > 0 && c.conn != nil && c.conn.IsConnected() {
		fetch := c.fetchContractDetails
		if fetch == nil {
			fetch = c.FetchContractDetails
		}
		if details, err := fetch(upper, fetchTimeout); err == nil && len(details) > 0 {
			detail := details[0]
			c.contractMu.Lock()
			c.contractCache[upper] = detail
			c.contractMu.Unlock()
			hasDetail = c.applyContractDetail(detail, &contract)
			validExchanges = detail.ValidExchanges
		}
	}

	if !hasDetail && asyncWarm {
		go c.asyncWarmContractDetails(upper, fetchTimeout)
	}

	elapsed := time.Since(start)
	c.recordContractTiming(symbol, elapsed, hasDetail && contract.ConID != 0)
	normalizeEquityRouting(&contract, primary, validExchanges)

	return contract, hasDetail
}

func (c *Connector) waitForContractDetails(symbol string, base Contract, detailsReady bool) (Contract, bool) {
	upper := strings.ToUpper(symbol)
	if (detailsReady && base.ConID != 0) || base.Symbol == "" {
		return base, detailsReady || base.ConID != 0
	}
	deadline := time.Now().Add(contractHydrationWait)
	contract := base
	for contract.ConID == 0 && time.Now().Before(deadline) {
		time.Sleep(contractHydrationPoll)
		c.contractMu.RLock()
		detail, ok := c.contractCache[upper]
		c.contractMu.RUnlock()
		if !ok {
			continue
		}
		contractCopy := contract
		if c.applyContractDetail(detail, &contractCopy) && contractCopy.ConID != 0 {
			normalizeEquityRouting(&contractCopy, contract.PrimaryExch, detail.ValidExchanges)
			return contractCopy, true
		}
	}
	return contract, detailsReady || contract.ConID != 0
}

func (c *Connector) asyncWarmContractDetails(symbol string, timeout time.Duration) {
	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	if details, err := c.FetchContractDetails(symbol, timeout); err == nil && len(details) > 0 {
		c.contractMu.Lock()
		c.contractCache[symbol] = details[0]
		c.contractMu.Unlock()
		c.clearInactiveCandidate(symbol)
		c.logInfo("Cached contract details for %s (PrimaryExch=%s)", symbol, details[0].PrimaryExch)
	}
}

const (
	minServerVerMdSizeMultiplier = 110
	minServerVerAggGroup         = 121
	minServerVerUnderlyingInfo   = 122
	minServerVerMarketRules      = 126
	minServerVerRealExpiration   = 134
	minServerVerStockType        = 152
	minServerVerFractionalSize   = 163
	minServerVerSizeRules        = 164
	minServerVerFundDataFields   = 179
	minServerVerLastTradeDate    = 182
	minServerVerIneligibility    = 186
)

// SeedContractDetails adds a caller-supplied contract to the Connector's
// in-memory cache when symbol is non-empty, detail has a non-zero ConID, and no
// resolved entry is already cached for that symbol. It never replaces a live
// resolved entry and performs no broker request. The result reports whether the
// seed was applied.
func (c *Connector) SeedContractDetails(symbol string, detail ContractDetailsLite) bool {
	if symbol == "" || detail.ConID == 0 {
		return false
	}
	key := strings.ToUpper(strings.TrimSpace(symbol))
	c.contractMu.Lock()
	defer c.contractMu.Unlock()
	if existing, ok := c.contractCache[key]; ok && existing.ConID != 0 {
		return false
	}
	if retired, ok := c.retiredContracts[key]; ok && retired == detail.ConID {
		// A persisted or sibling-lane copy of an identity this connector
		// already replaced; seeding it would redraw the code 200.
		return false
	}
	c.contractCache[key] = detail
	return true
}

// RetireContract records that IBKR rejected conID for symbol and drops a
// cached entry that still carries it. Later seeds of that identity are
// refused. The daemon uses it to carry a replacement one lane found to the
// other lane, so neither lane persists the retired identity again. It reports
// whether a cached entry was dropped.
func (c *Connector) RetireContract(symbol string, conID int) bool {
	key := strings.ToUpper(strings.TrimSpace(symbol))
	if key == "" || conID == 0 {
		return false
	}
	c.contractMu.Lock()
	defer c.contractMu.Unlock()
	c.recordRetiredContractLocked(key, conID)
	if cached, ok := c.contractCache[key]; ok && cached.ConID == conID {
		delete(c.contractCache, key)
		return true
	}
	return false
}

// RetiredContracts returns a caller-owned copy of the identities this
// connector has seen IBKR retire, by symbol.
func (c *Connector) RetiredContracts() map[string]int {
	c.contractMu.RLock()
	defer c.contractMu.RUnlock()
	out := make(map[string]int, len(c.retiredContracts))
	maps.Copy(out, c.retiredContracts)
	return out
}

func (c *Connector) recordRetiredContractLocked(key string, conID int) {
	if c.retiredContracts == nil {
		c.retiredContracts = make(map[string]int)
	}
	c.retiredContracts[key] = conID
}

// FetchContractDetails returns cached contract details for symbol when a
// resolved entry exists; otherwise it requests all matching rows and waits for
// the broker's completion marker. Identical in-flight requests are coalesced;
// each response handler still filters by request ID so unrelated contracts can
// resolve independently. On timeout it returns any rows already received
// together with [ErrContractDetailsTimeout].
func (c *Connector) FetchContractDetails(symbol string, timeout time.Duration) ([]ContractDetailsLite, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return nil, fmt.Errorf("symbol is required")
	}
	if _, inactive := c.inactiveReason(symbol); inactive {
		c.logDebug("Contract details fetch skipped for inactive symbol %s", symbol)
		return nil, ErrSymbolInactive
	}
	if cached := c.cachedContractDetail(symbol); cached != nil && cached.ConID != 0 {
		c.logDebug("Contract details fetch satisfied from cache symbol=%s conID=%d", symbol, cached.ConID)
		return []ContractDetailsLite{*cached}, nil
	}
	if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
		c.logDebug("Contract details fetch suppressed for %s (%v)", symbol, missErr)
		return nil, missErr
	}
	details, err := c.coalesceContractDetails("symbol\x00"+symbol, timeout, func(wireTimeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
		return c.fetchContractDetailsSymbolWire(symbol, wireTimeout, observe)
	})
	switch {
	case errors.Is(err, ErrContractNoDefinition):
		c.recordContractResolutionMiss(symbol)
	case err == nil && len(details) > 0:
		c.clearContractResolutionMiss(symbol)
	}
	return details, err
}

func (c *Connector) fetchContractDetailsSymbolWire(symbol string, timeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("IBKR connection not available")
	}
	// Prepare contract using the same classification as market data.
	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	secType, exchange, currency, primary := classifySymbol(symbol)
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	contract := Contract{Symbol: wireSymbol, SecType: secType, Exchange: exchange, Currency: currency}
	if primary != "" {
		contract.PrimaryExch = primary
	}
	detailsCh := make(chan ContractDetailsLite, 10)
	// The end marker is buffered: it arrives right behind the last detail,
	// while this waiter may still be handling that detail.
	doneCh := make(chan struct{}, 1)
	// stopCh releases the connection reader once nothing drains detailsCh.
	stopCh := make(chan struct{})
	serverVersion := c.conn.serverVersion
	reqID, err := c.conn.nextRequestID()
	if err != nil {
		return nil, err
	}

	c.logDebug("Contract details fetch start reqID=%d symbol=%s secType=%s exch=%s primary=%s currency=%s", reqID, symbol, contract.SecType, contract.Exchange, contract.PrimaryExch, contract.Currency)

	// Register temporary handlers
	dataHandlerID := c.conn.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			case <-stopCh:
			}
		}
	})

	endHandlerID := c.conn.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if len(fields) < 3 {
			return
		}
		rid, _ := strconv.Atoi(safeGet(fields, 2))
		if rid == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})

	req, releaseReq := c.registerContractDetailsRequest(reqID, resolutionKeyForSecType(symbol, secType))
	defer releaseReq()

	if err := c.conn.sendContractDetailsRequest(contract, reqID); err != nil {
		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		close(stopCh)
		return nil, err
	}

	// Wait for completion
	var results []ContractDetailsLite
	deadline := time.After(timeout)
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
			if observe != nil {
				observe(results)
			}
		case <-doneCh:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			results = drainQueuedContractDetails(detailsCh, results)
			close(stopCh)
			if len(results) == 0 {
				c.logDebug("Contract details fetch complete reqID=%d symbol=%s (0 rows)", reqID, symbol)
			} else {
				c.clearInactiveCandidate(symbol)
				first := results[0]
				// Populate the cache so callers that discard the
				// returned slice (e.g. the daemon's prewarm
				// goroutine) still warm contractCache for the
				// next prepareContract / ensureContractDetails
				// lookup. The guard matches deferContractDetailsCleanup:
				// don't clobber an already-resolved entry that
				// another path may have raced to populate.
				c.contractMu.Lock()
				if existing, ok := c.contractCache[symbol]; !ok || existing.ConID == 0 {
					c.contractCache[symbol] = first
				}
				c.contractMu.Unlock()
				c.logDebug("Contract details fetch success reqID=%d symbol=%s count=%d conID=%d exch=%s primary=%s local=%s class=%s",
					reqID, symbol, len(results), first.ConID, first.Exchange, first.PrimaryExch, first.LocalSymbol, first.TradingClass)
			}
			c.noteContractDetailsOutcome(nil, time.Now())
			return results, nil
		case err := <-req.fail:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			close(stopCh)
			c.logDebug("Contract details fetch rejected reqID=%d symbol=%s received=%d: %v", reqID, symbol, len(results), err)
			c.noteContractDetailsOutcome(err, time.Now())
			return results, err
		case <-deadline:
			c.deferContractDetailsCleanup(symbol, reqID, detailsCh, doneCh, stopCh, dataHandlerID, endHandlerID)
			c.logDebug("Contract details fetch timeout reqID=%d symbol=%s received=%d", reqID, symbol, len(results))
			c.noteContractDetailsOutcome(ErrContractDetailsTimeout, time.Now())
			return results, ErrContractDetailsTimeout
		}
	}
}

// resolutionKeyForSecType returns the key a definition rejection for this
// request should count against, or "" for derivative probes whose rejections
// are routine rather than evidence: option fan-outs request strike supersets
// where some triples are unlisted, and FX resolution quotes both pair
// directions when only one is listed.
func resolutionKeyForSecType(key, secType string) string {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "OPT", "FOP", "WAR", "BAG", "CASH":
		return ""
	}
	return key
}

func (c *Connector) fetchContractDetailsForContract(contract Contract, timeout time.Duration) ([]ContractDetailsLite, error) {
	contract = normalizeMarketDataContract(contract)
	if contract.Symbol == "" {
		return nil, fmt.Errorf("contract symbol is required")
	}
	key := MarketDataKeyForContract(contract)
	if _, inactive := c.inactiveReason(key); inactive {
		c.logDebug("Contract details fetch skipped for inactive routed contract %s", key)
		return nil, ErrSymbolInactive
	}
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	flightKey := "contract\x00" + contractDetailsFlightKey(contract)
	return c.coalesceContractDetails(flightKey, timeout, func(wireTimeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
		return c.fetchContractDetailsForContractWire(contract, key, wireTimeout, observe)
	})
}

func (c *Connector) fetchContractDetailsForContractWire(contract Contract, key string, timeout time.Duration, observe func([]ContractDetailsLite)) ([]ContractDetailsLite, error) {
	if !c.isConnected() {
		return nil, fmt.Errorf("IBKR connection not available")
	}

	lookup := contract
	if lookup.SecType == "STK" && lookup.ConID == 0 && lookup.PrimaryExch != "" &&
		(lookup.Exchange == "" || strings.EqualFold(lookup.Exchange, "SMART")) {
		lookup.Exchange = lookup.PrimaryExch
	}

	detailsCh := make(chan ContractDetailsLite, 10)
	// Buffered end marker and reader release, as in fetchContractDetailsSymbolWire.
	doneCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	defer close(stopCh)
	serverVersion := c.conn.serverVersion
	reqID, err := c.conn.nextRequestID()
	if err != nil {
		return nil, err
	}

	c.logDebug("Routed contract details fetch start reqID=%d key=%s secType=%s exch=%s primary=%s currency=%s",
		reqID, key, lookup.SecType, lookup.Exchange, lookup.PrimaryExch, lookup.Currency)

	dataHandlerID := c.conn.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			case <-stopCh:
			}
		}
	})

	endHandlerID := c.conn.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if len(fields) < 3 {
			return
		}
		rid, _ := strconv.Atoi(safeGet(fields, 2))
		if rid == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})

	req, releaseReq := c.registerContractDetailsRequest(reqID, resolutionKeyForSecType(key, contract.SecType))
	defer releaseReq()

	if err := c.conn.sendContractDetailsRequest(lookup, reqID); err != nil {
		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		return nil, err
	}

	var results []ContractDetailsLite
	deadline := time.After(timeout)
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
			if observe != nil {
				observe(results)
			}
		case <-doneCh:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			results = drainQueuedContractDetails(detailsCh, results)
			if len(results) > 0 {
				c.clearInactiveCandidate(key)
			}
			c.logDebug("Routed contract details fetch complete reqID=%d key=%s count=%d", reqID, key, len(results))
			c.noteContractDetailsOutcome(nil, time.Now())
			return results, nil
		case err := <-req.fail:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			c.logDebug("Routed contract details fetch rejected reqID=%d key=%s received=%d: %v", reqID, key, len(results), err)
			c.noteContractDetailsOutcome(err, time.Now())
			return results, err
		case <-deadline:
			c.conn.UnregisterHandler(msgContractData, dataHandlerID)
			c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
			c.logDebug("Routed contract details fetch timeout reqID=%d key=%s received=%d", reqID, key, len(results))
			c.noteContractDetailsOutcome(ErrContractDetailsTimeout, time.Now())
			return results, ErrContractDetailsTimeout
		}
	}
}

type contractDetailsFlight struct {
	done    chan struct{}
	results []ContractDetailsLite
	err     error
	waiters int
}

// contractDetailsSharedWireMinimum prevents a short-budget cache warmer from
// becoming the leader and ending the shared broker request before a concurrent
// history caller's longer budget can observe its terminal result. Every caller
// still returns on its own deadline; the detached wire flight remains bounded.
const contractDetailsSharedWireMinimum = 30 * time.Second

// coalesceContractDetails shares one identical wire request. Followers retain
// their own wait budget and timing out never cancels the leader; the flight may
// still populate the contract cache or deliver a terminal broker answer to
// callers whose budgets remain open.
func (c *Connector) coalesceContractDetails(key string, timeout time.Duration, fetch func(time.Duration, func([]ContractDetailsLite)) ([]ContractDetailsLite, error)) ([]ContractDetailsLite, error) {
	c.contractDetailsFlightMu.Lock()
	if c.contractDetailsFlights == nil {
		c.contractDetailsFlights = make(map[string]*contractDetailsFlight)
	}
	flight := c.contractDetailsFlights[key]
	if flight != nil {
		flight.waiters++
		c.contractDetailsFlightMu.Unlock()
		return c.waitForContractDetailsFlight(flight, timeout)
	}
	flight = &contractDetailsFlight{done: make(chan struct{}), waiters: 1}
	c.contractDetailsFlights[key] = flight
	c.contractDetailsFlightMu.Unlock()

	wireTimeout := max(timeout, contractDetailsSharedWireMinimum)
	go func() {
		results, err := fetch(wireTimeout, func(partial []ContractDetailsLite) {
			c.contractDetailsFlightMu.Lock()
			flight.results = cloneContractDetails(partial)
			c.contractDetailsFlightMu.Unlock()
		})
		c.contractDetailsFlightMu.Lock()
		flight.results = cloneContractDetails(results)
		flight.err = err
		delete(c.contractDetailsFlights, key)
		close(flight.done)
		c.contractDetailsFlightMu.Unlock()
	}()
	return c.waitForContractDetailsFlight(flight, timeout)
}

func (c *Connector) waitForContractDetailsFlight(flight *contractDetailsFlight, timeout time.Duration) ([]ContractDetailsLite, error) {
	select {
	case <-flight.done:
		return cloneContractDetails(flight.results), flight.err
	default:
	}
	if timeout <= 0 {
		return c.contractDetailsFlightPartial(flight), ErrContractDetailsTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-flight.done:
		return cloneContractDetails(flight.results), flight.err
	case <-timer.C:
		return c.contractDetailsFlightPartial(flight), ErrContractDetailsTimeout
	}
}

func (c *Connector) contractDetailsFlightPartial(flight *contractDetailsFlight) []ContractDetailsLite {
	c.contractDetailsFlightMu.Lock()
	defer c.contractDetailsFlightMu.Unlock()
	return cloneContractDetails(flight.results)
}

func cloneContractDetails(in []ContractDetailsLite) []ContractDetailsLite {
	if in == nil {
		return nil
	}
	return append([]ContractDetailsLite(nil), in...)
}

func contractDetailsFlightKey(contract Contract) string {
	contract = normalizeMarketDataContract(contract)
	return strings.Join([]string{
		strconv.Itoa(contract.ConID),
		strings.ToUpper(strings.TrimSpace(contract.Symbol)),
		strings.ToUpper(strings.TrimSpace(contract.SecType)),
		strings.TrimSpace(contract.Expiry),
		strconv.FormatFloat(contract.Strike, 'g', -1, 64),
		strings.ToUpper(strings.TrimSpace(contract.Right)),
		strconv.Itoa(contract.Multiplier),
		strings.ToUpper(strings.TrimSpace(contract.Exchange)),
		strings.ToUpper(strings.TrimSpace(contract.PrimaryExch)),
		strings.ToUpper(strings.TrimSpace(contract.Currency)),
		strings.ToUpper(strings.TrimSpace(contract.LocalSymbol)),
		strings.ToUpper(strings.TrimSpace(contract.TradingClass)),
		strings.ToUpper(strings.TrimSpace(contract.SecIDType)),
		strings.TrimSpace(contract.SecID),
	}, "\x00")
}

// contractDetailsLateGrace is how long the deferred cleanup goroutine
// keeps listening for ContractData frames after FetchContractDetails has
// already timed out and returned to its caller. A late frame within this
// window still populates the cache so the next prepareContract /
// ensureContractDetails call hits a warm entry without a fresh
// round-trip.
//
// Bumped from 3 s to 30 s after observing TWS gateways that respond to
// reqContractDetails between 15-45 s post-request — especially for thin
// CBOE indices (VIX3M) and FX (USD.JPY) in the first hour after a TWS
// cold start. Under 3 s of grace those late frames were always lost,
// which kept the regime row's hyg_50dma / weekly_change_pct fields
// missing for the entire daemon lifetime even though the underlying
// data was on its way. 30 s is short enough that a permanently
// unresponsive gateway still surfaces the failure within one regime
// interval, and the goroutine's handler-registration footprint is
// bounded by the number of distinct symbols (a handful).
const contractDetailsLateGrace = 30 * time.Second

// drainQueuedContractDetails appends details the reader queued before the end
// marker. A select that sees both channels ready may take the marker first.
func drainQueuedContractDetails(detailsCh <-chan ContractDetailsLite, results []ContractDetailsLite) []ContractDetailsLite {
	for {
		select {
		case d := <-detailsCh:
			results = append(results, d)
		default:
			return results
		}
	}
}

// deferContractDetailsCleanup takes over draining detailsCh after the caller's
// deadline and closes stopCh once nothing will drain it again.
func (c *Connector) deferContractDetailsCleanup(symbol string, reqID int, detailsCh <-chan ContractDetailsLite, doneCh <-chan struct{}, stopCh chan<- struct{}, dataHandlerID, endHandlerID uint64) {
	go func() {
		defer close(stopCh)
		timer := time.NewTimer(contractDetailsLateGrace)
		defer timer.Stop()

		var cachedDetail *ContractDetailsLite

	forLoop:
		for {
			select {
			case detail := <-detailsCh:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(contractDetailsLateGrace)

				if detail.Symbol != "" {
					d := detail // copy
					cachedDetail = &d
					// Under the symbol asked for, as the answer in time is:
					// the broker's symbol for an FX pair is its base
					// currency, which is also a listed ticker.
					c.contractMu.Lock()
					if existing, ok := c.contractCache[symbol]; !ok || existing.ConID == 0 {
						c.contractCache[symbol] = detail
					}
					c.contractMu.Unlock()
				}
			case <-doneCh:
				break forLoop
			case <-timer.C:
				break forLoop
			}
		}

		c.conn.UnregisterHandler(msgContractData, dataHandlerID)
		c.conn.UnregisterHandler(msgContractDataEnd, endHandlerID)

		if cachedDetail != nil {
			connectorLogger.Infof("[INFO] Contract details for %s arrived after timeout (reqID=%d, conID=%d)", symbol, reqID, cachedDetail.ConID)
		}

		for {
			select {
			case <-detailsCh:
			default:
				return
			}
		}
	}()
}

func (c *Connector) ensureContractDetails(symbol string, timeout time.Duration) (*ContractDetailsLite, error) {
	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return nil, ErrSymbolInactive
	}

	c.contractMu.RLock()
	if cached, ok := c.contractCache[symbol]; ok && cached.ConID != 0 {
		c.contractMu.RUnlock()
		return &cached, nil
	}
	c.contractMu.RUnlock()

	fetch := c.fetchContractDetails
	if fetch == nil {
		fetch = c.FetchContractDetails
	}
	details, err := fetch(symbol, timeout)
	if err != nil {
		return nil, err
	}
	if len(details) == 0 {
		return nil, fmt.Errorf("contract details unavailable for %s", symbol)
	}
	primary := details[0]
	c.contractMu.Lock()
	c.contractCache[symbol] = primary
	c.contractMu.Unlock()
	return &primary, nil
}

func (c *Connector) cachedContractDetail(symbol string) *ContractDetailsLite {
	symbol = strings.ToUpper(symbol)
	c.contractMu.RLock()
	defer c.contractMu.RUnlock()
	if detail, ok := c.contractCache[symbol]; ok {
		d := detail
		return &d
	}
	return nil
}

func (c *Connector) awaitContractDetail(symbol string, wait time.Duration) *ContractDetailsLite {
	return c.awaitContractDetailCtx(context.Background(), symbol, wait)
}

func (c *Connector) awaitContractDetailCtx(ctx context.Context, symbol string, wait time.Duration) *ContractDetailsLite {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	ticker := time.NewTicker(contractHydrationPoll)
	defer ticker.Stop()
	for {
		if detail := c.cachedContractDetail(symbol); detail != nil && detail.ConID != 0 {
			return detail
		}
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return nil
		case <-ticker.C:
		}
	}
}

func historicalTimeoutWithinContext(ctx context.Context, timeout time.Duration) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	if dl, ok := ctx.Deadline(); ok {
		remaining := time.Until(dl)
		if remaining <= 0 {
			return 0, context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	return timeout, nil
}

func safeGet(a []string, i int) string {
	if i >= 0 && i < len(a) {
		return a[i]
	}
	return ""
}

func parseIntSafe(s string) int {
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return v
}

// normalizeWireLastTradeDate reduces a lastTradeDateOrContractMonth wire value
// to its leading date token. The gateway appends the settlement time and zone
// for options ("20260729 15:00:00 US/Central"); the official IB decoders split
// on whitespace or hyphen and keep only the first token, and everything
// downstream — optionContractKey, the persisted contract cache, and OPT
// order-contract matching — expects the bare YYYYMMDD.
func normalizeWireLastTradeDate(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexAny(raw, " -"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func parseContractDetailsLite(fields []string, expectedReqID int, serverVersion int) (*ContractDetailsLite, bool) {
	if len(fields) <= 1 {
		return nil, false
	}

	idx := 1
	version := 8
	if serverVersion < minServerVerSizeRules {
		version = parseIntSafe(safeGet(fields, idx))
		idx++
	}

	reqID := expectedReqID
	if version >= 3 {
		parsedReqID := parseIntSafe(safeGet(fields, idx))
		idx++
		if parsedReqID != 0 {
			reqID = parsedReqID
		}
	}
	if expectedReqID != 0 && reqID != expectedReqID {
		return nil, false
	}

	symbol := strings.TrimSpace(safeGet(fields, idx))
	idx++
	secType := strings.TrimSpace(safeGet(fields, idx))
	idx++

	// Last trade date / contract month — for OPT this is the expiry YYYYMMDD.
	expiry := normalizeWireLastTradeDate(safeGet(fields, idx))
	idx++
	if serverVersion >= minServerVerLastTradeDate {
		idx++
	}

	// Strike and right.
	strikeStr := safeGet(fields, idx)
	idx++
	right := strings.TrimSpace(safeGet(fields, idx))
	idx++
	strike := 0.0
	if v, err := strconv.ParseFloat(strikeStr, 64); err == nil {
		strike = v
	}

	exchange := strings.TrimSpace(safeGet(fields, idx))
	idx++
	currency := strings.TrimSpace(safeGet(fields, idx))
	idx++

	localSymbol := strings.TrimSpace(safeGet(fields, idx))
	idx++
	_ = safeGet(fields, idx) // market name
	idx++
	tradingClass := strings.TrimSpace(safeGet(fields, idx))
	idx++

	conID := parseIntSafe(safeGet(fields, idx))
	idx++
	minTick := 0.0
	if v, err := strconv.ParseFloat(strings.TrimSpace(safeGet(fields, idx)), 64); err == nil && v > 0 {
		minTick = v
	}
	idx++

	if serverVersion >= minServerVerMdSizeMultiplier && serverVersion < minServerVerSizeRules {
		idx++ // md size multiplier (deprecated)
	}

	multiplier := parseIntSafe(safeGet(fields, idx))
	idx++
	_ = safeGet(fields, idx) // order types
	idx++
	_ = safeGet(fields, idx) // valid exchanges
	idx++

	priceMagnifier := 0
	if version >= 2 {
		priceMagnifier = parseIntSafe(safeGet(fields, idx))
		idx++
	}
	underConID := 0
	if version >= 4 {
		underConID = parseIntSafe(safeGet(fields, idx))
		idx++
	}

	primaryExch := ""
	if version >= 5 {
		idx++ // long name
		primaryExch = strings.TrimSpace(safeGet(fields, idx))
		idx++
	}

	timeZoneID := ""
	tradingHours := ""
	liquidHours := ""
	if version >= 6 {
		idx++                    // contractMonth
		_ = safeGet(fields, idx) // industry: strict full-frame decoder owns classification
		idx++
		_ = safeGet(fields, idx) // category: strict full-frame decoder owns classification
		idx++
		_ = safeGet(fields, idx) // subcategory: strict full-frame decoder owns classification
		idx++
		timeZoneID = safeGet(fields, idx)
		idx++
		tradingHours = safeGet(fields, idx)
		idx++
		liquidHours = safeGet(fields, idx)
	}

	industry, category, subcategory, stockType := "", "", "", ""
	validExchanges, marketRuleIDs := "", ""
	minSize, sizeIncrement := 0.0, 0.0
	if classification, ok := parseContractDetailsClassification(fields, serverVersion); ok {
		validExchanges, marketRuleIDs = classification.validExchanges, classification.marketRuleIDs
		industry = classification.industry
		category = classification.category
		subcategory = classification.subcategory
		stockType = classification.stockType
		minSize, sizeIncrement = classification.minSize, classification.sizeIncrement
	}

	return &ContractDetailsLite{
		ValidExchanges: validExchanges, MarketRuleIDs: marketRuleIDs,
		ReqID:        reqID,
		Symbol:       symbol,
		SecType:      secType,
		Expiry:       expiry,
		Strike:       strike,
		Right:        right,
		Exchange:     exchange,
		PrimaryExch:  primaryExch,
		Currency:     currency,
		ConID:        conID,
		UnderConID:   underConID,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClass,
		Multiplier:   multiplier,
		Industry:     industry,
		Category:     category,
		Subcategory:  subcategory,
		StockType:    stockType,
		TimeZoneID:   timeZoneID,
		TradingHours: tradingHours,
		LiquidHours:  liquidHours,
		MinTick:      minTick,
		MinSize:      minSize, SizeIncrement: sizeIncrement,
		PriceMagnifier: priceMagnifier,
	}, true
}

type contractDetailsClassification struct {
	validExchanges string
	marketRuleIDs  string
	industry       string
	category       string
	subcategory    string
	stockType      string
	// minSize and sizeIncrement are the broker's size rules (server 164+),
	// 0 when absent.
	minSize, sizeIncrement float64
}

// parseContractDetailsClassification follows the official contractData
// decoder from the message ID through every field after StockType. The
// classification tuple is authoritative only when the entire versioned frame
// is present, numeric/count/boolean fields have their declared wire types, and
// no unconsumed field remains other than the encoding's terminal empty field.
// The general contract parser remains tolerant so old partial fixtures can
// still supply routing fields, but a partial or shifted frame can never supply
// issuer classification.
func parseContractDetailsClassification(fields []string, serverVersion int) (contractDetailsClassification, bool) {
	cursor := contractDetailsWireCursor{fields: fields, ok: true}
	messageID, ok := cursor.integer()
	if !ok || messageID != msgContractData {
		return contractDetailsClassification{}, false
	}

	version := 8
	if serverVersion < minServerVerSizeRules {
		version, ok = cursor.integer()
		if !ok || version < 1 || version > 8 {
			return contractDetailsClassification{}, false
		}
	}
	if version >= 3 {
		if _, ok = cursor.integer(); !ok { // reqID
			return contractDetailsClassification{}, false
		}
	}

	_ = cursor.string() // symbol
	secType := cursor.string()
	_ = cursor.string() // lastTradeDateOrContractMonth
	if serverVersion >= minServerVerLastTradeDate {
		_ = cursor.string() // lastTradeDate
	}
	if !cursor.number() { // strike
		return contractDetailsClassification{}, false
	}
	_ = cursor.string()                // right
	_ = cursor.string()                // exchange
	_ = cursor.string()                // currency
	_ = cursor.string()                // localSymbol
	_ = cursor.string()                // marketName
	_ = cursor.string()                // tradingClass
	if _, ok = cursor.integer(); !ok { // conID
		return contractDetailsClassification{}, false
	}
	if !cursor.number() { // minTick
		return contractDetailsClassification{}, false
	}
	if serverVersion >= minServerVerMdSizeMultiplier && serverVersion < minServerVerSizeRules {
		if _, ok = cursor.integer(); !ok { // deprecated mdSizeMultiplier
			return contractDetailsClassification{}, false
		}
	}
	_ = cursor.string()               // multiplier is a protocol string
	_ = cursor.string()               // orderTypes
	validExchanges := cursor.string() // aligned with marketRuleIDs
	if version >= 2 {
		if _, ok = cursor.integer(); !ok { // priceMagnifier
			return contractDetailsClassification{}, false
		}
	}
	if version >= 4 {
		if _, ok = cursor.integer(); !ok { // underConID
			return contractDetailsClassification{}, false
		}
	}
	if version >= 5 {
		_ = cursor.string() // longName
		_ = cursor.string() // primaryExchange
	}

	classification := contractDetailsClassification{validExchanges: validExchanges}
	if version >= 6 {
		_ = cursor.string() // contractMonth
		classification.industry = strings.TrimSpace(cursor.string())
		classification.category = strings.TrimSpace(cursor.string())
		classification.subcategory = strings.TrimSpace(cursor.string())
		_ = cursor.string() // timeZoneID
		_ = cursor.string() // tradingHours
		_ = cursor.string() // liquidHours
	}
	if version >= 8 {
		_ = cursor.string()   // evRule
		if !cursor.number() { // evMultiplier is double in current Java/C++ clients
			return contractDetailsClassification{}, false
		}
	}
	if version >= 7 && !cursor.stringPairs() { // secIdList
		return contractDetailsClassification{}, false
	}
	if serverVersion >= minServerVerAggGroup {
		if _, ok = cursor.integer(); !ok {
			return contractDetailsClassification{}, false
		}
	}
	if serverVersion >= minServerVerUnderlyingInfo {
		_ = cursor.string() // underSymbol
		_ = cursor.string() // underSecType
	}
	if serverVersion >= minServerVerMarketRules {
		classification.marketRuleIDs = cursor.string()
	}
	if serverVersion >= minServerVerRealExpiration {
		_ = cursor.string() // realExpirationDate
	}
	if serverVersion >= minServerVerStockType {
		classification.stockType = strings.TrimSpace(cursor.string())
	}
	if serverVersion >= minServerVerFractionalSize && serverVersion < minServerVerSizeRules {
		if !cursor.number() { // deprecated sizeMinTick
			return contractDetailsClassification{}, false
		}
	}
	if serverVersion >= minServerVerSizeRules {
		// minSize, sizeIncrement, suggestedSizeIncrement
		minSize, ok1 := cursor.numberValue()
		sizeIncrement, ok2 := cursor.numberValue()
		if !ok1 || !ok2 || !cursor.number() {
			return contractDetailsClassification{}, false
		}
		classification.minSize, classification.sizeIncrement = minSize, sizeIncrement
	}
	if serverVersion >= minServerVerFundDataFields && strings.EqualFold(strings.TrimSpace(secType), "FUND") {
		for range 7 { // name through management fee
			_ = cursor.string()
		}
		for range 3 { // closed flags
			if !cursor.boolean() {
				return contractDetailsClassification{}, false
			}
		}
		for range 7 { // amount through asset type
			_ = cursor.string()
		}
	}
	if serverVersion >= minServerVerIneligibility && !cursor.stringPairs() {
		return contractDetailsClassification{}, false
	}
	if !cursor.complete() {
		return contractDetailsClassification{}, false
	}
	return classification, true
}

type contractDetailsWireCursor struct {
	fields []string
	idx    int
	ok     bool
}

func (c *contractDetailsWireCursor) string() string {
	if !c.ok || c.idx >= len(c.fields) {
		c.ok = false
		return ""
	}
	value := c.fields[c.idx]
	c.idx++
	return value
}

func (c *contractDetailsWireCursor) integer() (int, bool) {
	value := strings.TrimSpace(c.string())
	if !c.ok {
		return 0, false
	}
	if value == "" {
		return 0, true
	}
	parsed, err := strconv.Atoi(value)
	return parsed, err == nil
}

func (c *contractDetailsWireCursor) number() bool {
	value := strings.TrimSpace(c.string())
	if !c.ok || value == "" {
		return c.ok
	}
	parsed, err := strconv.ParseFloat(value, 64)
	return err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
}

// numberValue is number with the value read: 0 for an empty field.
func (c *contractDetailsWireCursor) numberValue() (float64, bool) {
	value := strings.TrimSpace(c.string())
	if !c.ok || value == "" {
		return 0, c.ok
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return 0, false
	}
	return parsed, true
}

func (c *contractDetailsWireCursor) boolean() bool {
	value := strings.TrimSpace(c.string())
	return c.ok && (value == "" || value == "0" || value == "1")
}

func (c *contractDetailsWireCursor) stringPairs() bool {
	count, ok := c.integer()
	if !ok || count < 0 || count > (len(c.fields)-c.idx)/2 {
		c.ok = false
		return false
	}
	for range count {
		_ = c.string()
		_ = c.string()
	}
	return c.ok
}

func (c *contractDetailsWireCursor) complete() bool {
	if !c.ok || c.idx == len(c.fields) {
		return c.ok
	}
	return c.idx+1 == len(c.fields) && c.fields[c.idx] == ""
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

// sharedGenericTicks is the wire generic-tick set requested for shared
// streaming subscriptions (OI, vol/IV, misc stats, mark price, RTVolume,
// shortable).
const sharedGenericTicks = "100,101,104,106,165,221,233,236"

// SubscribeMarketData ensures a symbol-keyed streaming subscription exists.
// Repeating the call for the same normalized symbol is a no-op, including from
// concurrent callers. ctx must be non-nil and bounds acquisition of a
// market-data slot. fields is retained as subscription metadata; the wire tick
// set is selected by the Connector. The slice is not copied and must not be
// mutated while subscribed. When disconnected, the method records a local
// subscription with no live request. Use [Connector.UnsubscribeMarketData] for
// cleanup.
func (c *Connector) SubscribeMarketData(ctx context.Context, symbol string, fields []string) error {
	_, err := c.subscribeMarketData(ctx, symbol, fields, externalQuoteReader)
	return err
}

// subscribeMarketData is SubscribeMarketData for one kind of reader. It
// returns the line the reader was counted on, nil when none holds it.
func (c *Connector) subscribeMarketData(ctx context.Context, symbol string, fields []string, reader quoteReader) (*Subscription, error) {
	symbol = strings.ToUpper(symbol)
	if reason, inactive := c.inactiveReason(symbol); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping SubscribeMarketData for inactive symbol %s (%s)", symbol, reason)
		return nil, ErrSymbolInactive
	}
	defaultRouteKey := DefaultMarketDataKeyForSymbol(symbol)
	if defaultRouteKey != "" && defaultRouteKey != symbol {
		if reason, inactive := c.inactiveReason(defaultRouteKey); inactive {
			if reason == "" {
				reason = "inactive"
			}
			c.logDebug("Skipping SubscribeMarketData for inactive route %s (%s)", defaultRouteKey, reason)
			return nil, ErrSymbolInactive
		}
	}

	// An unresolved symbol inside its definition-miss backoff must not fall
	// through to the bare reqMktData path below: that wire request draws its
	// own code-200 answer per call, which is the retry-loop shape the backoff
	// exists to stop. A cached contract means the miss is stale — let it pass.
	if !c.hasActiveContract(symbol) {
		if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
			c.logDebug("Skipping SubscribeMarketData for %s (%v)", symbol, missErr)
			return nil, missErr
		}
	}
	c.subMu.Lock()
	if sub, exists := c.subscriptions[symbol]; exists {
		sub.addQuoteReader(reader)
		reqID := sub.ReqID
		c.subMu.Unlock()
		marketDataLogger.Debugf("%s: SubscribeMarketData(%s) is a no-op; existing subscription reqID=%d", c.name, symbol, reqID)
		return sub, nil
	}
	c.subMu.Unlock()

	spec := mdReplaySpec{symbol: symbol}
	if c.conn != nil && c.conn.IsConnected() {
		contract, ready := c.prepareContract(symbol, 2*time.Second, true)
		contract, ready = c.waitForContractDetails(symbol, contract, ready)
		if !ready && contract.ConID == 0 {
			if missErr := c.contractResolutionMissFor(symbol); missErr != nil {
				return nil, missErr
			}
		}
		if ready {
			spec = mdReplaySpec{contract: contract, genericTicks: sharedGenericTicks}
		} else {
			spec.primaryExch = contract.PrimaryExch
		}
	}
	return c.subscribeSharedQuote(ctx, symbol, fields, spec, reader)
}

// SubscribeMarketDataWithContract ensures a streaming subscription exists for
// an explicitly routed contract and returns its [MarketDataKeyForContract] key.
// Repeating the same route is a no-op. ctx must be non-nil and bounds slot
// acquisition. fields is retained as metadata; the Connector selects the wire
// tick set. The slice is not copied and must not be mutated while subscribed.
// When disconnected, it records a local subscription with ReqID zero.
func (c *Connector) SubscribeMarketDataWithContract(ctx context.Context, contract Contract, fields []string) (string, error) {
	contract = normalizeMarketDataContract(contract)
	contract = c.hydrateExplicitMarketDataContract(contract)
	key := MarketDataKeyForContract(contract)
	if key == "" {
		return "", fmt.Errorf("contract symbol is required for market data")
	}
	if err := c.routedSubscribeGate(key); err != nil {
		return key, err
	}
	// The gates run first, and again on a changed route: a suppressed subscribe
	// asks the broker nothing, and a listing's own route has its own verdict.
	contract = c.routeListingForRead(contract)
	if routed := MarketDataKeyForContract(contract); routed != key {
		key = routed
		if err := c.routedSubscribeGate(key); err != nil {
			return key, err
		}
	}

	ticks := sharedGenericTicks
	if isBondMarketDataContract(contract) {
		ticks = ""
	}
	_, err := c.subscribeSharedQuote(ctx, key, fields, mdReplaySpec{contract: contract, genericTicks: ticks}, externalQuoteReader)
	return key, err
}

// SubscribeMarketDataWithContractForSession creates a short-lived,
// non-sharing subscription for one exact positive-ConID contract, or one
// explicit CASH/IDEALPRO currency pair, on binding's physical socket. The
// unique key prevents a symbol/route cache entry from a different contract or
// socket satisfying broker-write evidence.
func (c *Connector) SubscribeMarketDataWithContractForSession(ctx context.Context, binding ConnectorSessionBinding, contract Contract, fields []string) (string, error) {
	if c == nil || !c.SessionCurrent(binding) {
		return "", fmt.Errorf("broker session changed before exact quote request")
	}
	contract = normalizeMarketDataContract(contract)
	if contract.ConID <= 0 && !isExplicitSessionFXContract(contract) {
		return "", fmt.Errorf("exact quote contract requires positive ConID or explicit CASH/IDEALPRO pair")
	}
	baseKey := MarketDataKeyForContract(contract)
	if baseKey == "" {
		return "", fmt.Errorf("contract symbol is required for market data")
	}
	key := baseKey + exactQuoteKeyMarker + strconv.FormatUint(c.exactQuoteSeq.Add(1), 10)
	conn := binding.connection
	cleanupPrepared := func(reqID int) {
		c.subMu.Lock()
		if sub := c.subscriptions[key]; sub != nil && sub.ReqID == reqID && sub.SessionEpoch == binding.epoch {
			delete(c.subscriptions, key)
		}
		if c.reqIDMap[reqID] == key {
			delete(c.reqIDMap, reqID)
		}
		c.subMu.Unlock()
	}
	wireContract := contract
	normalizeResolvedOptionMarketDataContract(&wireContract)
	genericTicks := OptionSubscriptionGenericTicks + ",165,221,233,236"
	if isBondMarketDataContract(wireContract) {
		// The stock and option tick lists are not defined for bonds.
		genericTicks = ""
	}
	reqID, err := conn.requestMarketDataWithContractForEpoch(ctx, wireContract, genericTicks, false, false, binding.epoch, func(reqID int) func() {
		c.subMu.Lock()
		c.reqIDMap[reqID] = key
		c.subscriptions[key] = &Subscription{
			Symbol: key, ReqID: reqID, Fields: fields, LastTime: time.Now(), SessionEpoch: binding.epoch,
			exactContract: wireContract, exactSession: binding,
			RejectCh: make(chan SubscriptionRejection, 1),
		}
		c.subMu.Unlock()
		return func() { cleanupPrepared(reqID) }
	})
	if err != nil {
		return "", err
	}
	if !c.SessionCurrent(binding) {
		cleanupPrepared(reqID)
		binding.connection.releaseMarketDataSlotAtEpoch(reqID, binding.epoch)
		return "", fmt.Errorf("broker session changed during exact quote request")
	}
	return key, nil
}

func isExplicitSessionFXContract(contract Contract) bool {
	return contract.ConID == 0 &&
		strings.EqualFold(strings.TrimSpace(contract.SecType), "CASH") &&
		strings.EqualFold(strings.TrimSpace(contract.Exchange), "IDEALPRO") &&
		strings.TrimSpace(contract.Symbol) != "" &&
		strings.TrimSpace(contract.Currency) != "" &&
		!strings.EqualFold(strings.TrimSpace(contract.Symbol), strings.TrimSpace(contract.Currency))
}

// UnsubscribeMarketDataForSession removes only the exact subscription created
// on binding and emits a cancel solely when that physical socket is still
// current. A retired cleanup can never cancel a successor subscription.
func (c *Connector) UnsubscribeMarketDataForSession(ctx context.Context, binding ConnectorSessionBinding, key string) error {
	c.subMu.Lock()
	sub := c.subscriptions[key]
	if sub == nil || sub.SessionEpoch != binding.epoch {
		c.subMu.Unlock()
		return nil
	}
	delete(c.subscriptions, key)
	if c.reqIDMap[sub.ReqID] == key {
		delete(c.reqIDMap, sub.ReqID)
	}
	c.subMu.Unlock()
	if !c.SessionCurrent(binding) {
		binding.connection.releaseMarketDataSlotAtEpoch(sub.ReqID, binding.epoch)
		return nil
	}
	return binding.connection.releaseMarketDataLineForEpoch(ctx, sub.ReqID, binding.epoch)
}

// routedSubscribeGate refuses a routed subscribe the broker has already answered.
func (c *Connector) routedSubscribeGate(key string) error {
	if reason, inactive := c.inactiveReason(key); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping routed SubscribeMarketData for %s (%s)", key, reason)
		return ErrSymbolInactive
	}
	// A routed subscribe can carry a position-derived ConID the broker no
	// longer resolves (delisting): the request itself then draws code 200 on
	// every poll cycle with no contract-details fetch involved, so the
	// definition-miss backoff must gate this path too.
	if missErr := c.contractResolutionMissFor(key); missErr != nil {
		c.logDebug("Skipping routed SubscribeMarketData for %s (%v)", key, missErr)
		return missErr
	}
	return nil
}

func (c *Connector) hydrateExplicitMarketDataContract(contract Contract) Contract {
	if contract.ConID != 0 || contract.Symbol == "" {
		return contract
	}
	detail := c.cachedContractDetail(contract.Symbol)
	if detail == nil || detail.ConID == 0 || !cachedDetailCanRoute(*detail, contract) {
		return contract
	}
	candidate := contract
	if !c.applyContractDetail(*detail, &candidate) {
		return contract
	}
	normalizeEquityRouting(&candidate, contract.PrimaryExch, detail.ValidExchanges)
	if explicitContractRouteMatches(contract, candidate) {
		return candidate
	}
	return contract
}

func explicitContractRouteMatches(requested, candidate Contract) bool {
	if requested.Currency != "" && candidate.Currency != "" && !strings.EqualFold(requested.Currency, candidate.Currency) {
		return false
	}
	reqExchange := strings.ToUpper(strings.TrimSpace(requested.Exchange))
	reqPrimary := strings.ToUpper(strings.TrimSpace(requested.PrimaryExch))
	candExchange := strings.ToUpper(strings.TrimSpace(candidate.Exchange))
	candPrimary := strings.ToUpper(strings.TrimSpace(candidate.PrimaryExch))
	if reqPrimary != "" {
		return reqPrimary == candPrimary || reqPrimary == candExchange
	}
	if reqExchange == "" || reqExchange == "SMART" {
		return true
	}
	return reqExchange == candExchange || reqExchange == candPrimary
}

// EnsureMarketDataSubscription creates a live symbol subscription or refreshes
// one whose last observed tick is at least staleAfter old. A staleAfter value
// of zero or less disables age-based refresh. The boolean reports whether a new
// wire request was sent. ctx must be non-nil and bounds market-data slot
// acquisition; unavailable, inactive, entitlement, and request failures are
// returned.
func (c *Connector) EnsureMarketDataSubscription(ctx context.Context, symbol string, fields []string, staleAfter time.Duration) (bool, error) {
	return c.ensureMarketDataSubscription(ctx, symbol, fields, staleAfter, false)
}

// ensureMarketDataSubscription is the implementation behind the public
// staleness refresh and the entitlement-scoped delayed fallback. When
// resetObservations is true, stale prices and per-request state are cleared
// before the replacement wire request, so the caller cannot mistake the prior
// request's cached tick for evidence produced under the new data mode.
func (c *Connector) ensureMarketDataSubscription(ctx context.Context, symbol string, fields []string, staleAfter time.Duration, resetObservations bool) (bool, error) {
	symbol = strings.ToUpper(symbol)
	if reason, inactive := c.inactiveReason(symbol); inactive {
		if reason == "" {
			reason = "inactive"
		}
		c.logDebug("Skipping EnsureMarketDataSubscription for inactive symbol %s (%s)", symbol, reason)
		return false, ErrSymbolInactive
	}
	if absErr := c.marketDataAbsenceFor(symbol); absErr != nil {
		c.logDebug("Skipping EnsureMarketDataSubscription for %s (%v)", symbol, absErr)
		return false, absErr
	}
	c.subMu.Lock()
	var (
		existed       bool
		oldReqID      int
		oldWireCancel bool
		oldConn       *Connection
	)
	if sub, exists := c.subscriptions[symbol]; exists {
		if !resetObservations && (staleAfter <= 0 || time.Since(sub.LastTime) < staleAfter) {
			c.subMu.Unlock()
			// Already subscribed and fresh enough
			return false, nil
		}
		existed = true
		if sub.ReqID != 0 {
			oldReqID = sub.ReqID
			oldWireCancel = wireCancelNeeded(sub)
			oldConn = c.conn
			// Reset subscription metadata so the new request can cleanly
			// re-register. The cancelled id leaves the map too: a 200 or
			// 354 TWS had queued for it must not be read as the
			// replacement's verdict.
			delete(c.reqIDMap, sub.ReqID)
			sub.ReqID = 0
			sub.Observed = false
			// Drain any stale rejection left by the previous reqID so
			// the next poller doesn't fast-abort on it.
			if sub.RejectCh != nil {
				select {
				case <-sub.RejectCh:
				default:
				}
			} else {
				sub.RejectCh = make(chan SubscriptionRejection, 1)
			}
		}
		if resetObservations {
			resetSubscriptionObservations(sub)
		}
	}
	c.subMu.Unlock()

	// Cancel any stale line and hydrate/request outside c.subMu so the single
	// IBKR TCP reader goroutine is never blocked behind contract hydration or
	// rate-limited wire I/O.
	if oldReqID != 0 && oldConn != nil {
		if oldConn.IsConnected() && oldWireCancel {
			if err := oldConn.releaseMarketDataLineForEpoch(context.Background(), oldReqID, oldConn.BrokerSessionEpoch()); err != nil {
				marketDataLogger.Warnf("%s: Failed to cancel stale market data for %s (ReqID: %d): %v", c.name, symbol, oldReqID, err)
			}
		} else {
			oldConn.releaseMarketDataSlot(oldReqID)
		}
	}

	if !c.IsReady() {
		return false, fmt.Errorf("IBKR connection not ready")
	}

	contract, hasDetail := c.prepareContract(symbol, 2*time.Second, true)
	contract, hasDetail = c.waitForContractDetails(symbol, contract, hasDetail)
	if contract.SecType == "STK" && !hasDetail && contract.ConID == 0 {
		contract.PrimaryExch = ""
	}
	hydrated := hasDetail || contract.ConID != 0
	if !hydrated {
		if late := c.awaitContractDetail(symbol, contractHydrationGrace); late != nil {
			if c.applyContractDetail(*late, &contract) && contract.ConID != 0 {
				hydrated = true
			}
		}
	}
	if !hydrated {
		return false, fmt.Errorf("contract details pending for %s", symbol)
	}
	contract = c.routeListingForRead(contract)
	sentCurrency := contract.Currency

	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !c.IsReady() {
		return false, fmt.Errorf("IBKR connection not ready")
	}
	reqID, err := conn.RequestMarketDataWithContract(ctx, contract, "100,101,104,106,165,221,233,236", false, false)
	if err != nil {
		if existed {
			marketDataLogger.Warnf("%s: Failed to refresh market data for %s: %v", c.name, symbol, err)
		} else {
			marketDataLogger.Warnf("%s: Failed to request market data for %s: %v", c.name, symbol, err)
		}
		return false, err
	}

	var releaseDuplicate bool
	c.subMu.Lock()
	if sub, exists := c.subscriptions[symbol]; exists {
		if sub.ReqID != 0 {
			releaseDuplicate = true
		} else {
			c.reqIDMap[reqID] = symbol
			sub.ReqID = reqID
			sub.readCurrency = sentCurrency
			sub.LastTime = time.Now()
		}
	} else if existed {
		// Unsubscribed concurrently while refreshing.
		releaseDuplicate = true
	} else {
		c.reqIDMap[reqID] = symbol
		c.subscriptions[symbol] = &Subscription{
			Symbol:       symbol,
			ReqID:        reqID,
			Fields:       fields,
			LastTime:     time.Now(),
			RejectCh:     make(chan SubscriptionRejection, 1),
			readCurrency: sentCurrency,
		}
	}
	c.subMu.Unlock()

	if releaseDuplicate {
		if conn.IsConnected() {
			_ = conn.releaseMarketDataLineForEpoch(context.Background(), reqID, conn.BrokerSessionEpoch())
		} else {
			conn.releaseMarketDataSlot(reqID)
		}
		return false, nil
	}
	if existed {
		marketDataLogger.Debugf("%s: Refreshed market data subscription for %s (ReqID: %d)", c.name, symbol, reqID)
	} else {
		marketDataLogger.Debugf("%s: Subscribed to market data for %s (ReqID: %d)", c.name, symbol, reqID)
	}
	return true, nil
}

func resetSubscriptionObservations(sub *Subscription) {
	if sub == nil {
		return
	}
	sub.LastPrice = 0
	sub.Bid = 0
	sub.Ask = 0
	sub.MarkPrice = 0
	sub.BidSize = 0
	sub.AskSize = 0
	sub.Volume = 0
	sub.VolumeObserved = false
	sub.VolumeAt = time.Time{}
	sub.AvgVolume = 0
	sub.OpenInt = 0
	sub.OpenIntObserved = false
	sub.ShortableShares = 0
	sub.ShortableObserved = false
	sub.ShortableTickAt = time.Time{}
	sub.PrevClose = 0
	sub.Open = 0
	sub.High = 0
	sub.Low = 0
	sub.Week13Low = 0
	sub.Week13High = 0
	sub.Week26Low = 0
	sub.Week26High = 0
	sub.Week52Low = 0
	sub.Week52High = 0
	sub.bidYield, sub.askYield, sub.lastYield = nil, nil, nil
	sub.LastAt = time.Time{}
	sub.BidAt = time.Time{}
	sub.AskAt = time.Time{}
	sub.MarkAt = time.Time{}
	sub.CloseAt = time.Time{}
	sub.LastTradeTime = time.Time{}
	sub.LastTickAt = time.Time{}
	sub.LastPriceTickAt = time.Time{}
	sub.IV = 0
	sub.LastTime = time.Time{}
	sub.Observed = false
	sub.delayedTicks = false
	sub.rejectedReqID = 0
}

// UnsubscribeMarketData drops the streaming reader of the normalized symbol or
// route key. When no brief-quote or other option reader still holds the line,
// it removes the line from the local subscription cache and best-effort
// cancels its live broker request. It is idempotent when no matching
// subscription exists. For routed subscriptions,
// pass the key returned by [Connector.SubscribeMarketDataWithContract].
func (c *Connector) UnsubscribeMarketData(symbol string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return c.UnsubscribeMarketDataContext(ctx, symbol)
}

// UnsubscribeMarketDataContext removes a shared cache entry and best-effort
// cancels on its originating session. It does not hold the cache mutex during
// wire I/O. The caller owns the cancellation deadline.
func (c *Connector) UnsubscribeMarketDataContext(ctx context.Context, symbol string) error {
	return c.unsubscribeMarketData(ctx, symbol, nil, nil)
}

func (c *Connector) unsubscribeMarketData(ctx context.Context, symbol string, binding *ConnectorSessionBinding, expected *Subscription) error {
	return c.unsubscribeQuoteReader(ctx, symbol, binding, expected, externalQuoteReader)
}

// UnsubscribeSharedMarketDataForSession releases a shared line only if binding still
// names the cache generation. Retired callers cannot remove a successor line.
func (c *Connector) UnsubscribeSharedMarketDataForSession(ctx context.Context, binding ConnectorSessionBinding, symbol string) error {
	return c.unsubscribeMarketData(ctx, symbol, &binding, nil)
}

// unsubscribeQuoteReader drops one reader of a line and removes the line,
// cancelling it on the wire, when no reader is left. The count and the
// removal are one lock hold.
func (c *Connector) unsubscribeQuoteReader(ctx context.Context, symbol string, binding *ConnectorSessionBinding, expected *Subscription, reader quoteReader) error {
	symbol = strings.ToUpper(symbol)
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	var epoch uint64
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	c.subMu.Lock()
	if binding != nil {
		if !c.SessionCurrent(*binding) {
			c.subMu.Unlock()
			return nil
		}
		conn = binding.connection
		epoch = binding.epoch
	}
	sub, exists := c.subscriptions[symbol]
	if !exists || expected != nil && sub != expected {
		c.subMu.Unlock()
		return nil
	}
	if reader == briefQuoteReader {
		if sub.briefReaders > 0 {
			sub.briefReaders--
		}
		if sub.briefReaders > 0 || sub.externalReaders > 0 || sub.optionReaders > 0 {
			c.subMu.Unlock()
			return nil
		}
	} else {
		if sub.optionReaders > 1 {
			sub.optionReaders--
			c.subMu.Unlock()
			return nil
		}
		if sub.briefReaders > 0 {
			sub.externalReaders = 0
			c.subMu.Unlock()
			return nil
		}
	}
	if sub.optionSession.connection != nil {
		conn, epoch = sub.optionSession.connection, sub.optionSession.epoch
	}
	if sub.liveRetryTimer != nil {
		sub.liveRetryTimer.Stop()
	}
	delete(c.subscriptions, symbol)
	if c.reqIDMap[sub.ReqID] == symbol {
		delete(c.reqIDMap, sub.ReqID)
	}
	reqID, wire := sub.ReqID, wireCancelNeeded(sub)
	// Keep admission closed until the retired option route is removed. A
	// replacement socket may reuse this request ID for the same option key.
	c.optMu.Lock()
	if c.optReqIDs[reqID] == symbol {
		delete(c.optReqIDs, reqID)
	}
	c.optMu.Unlock()
	c.subMu.Unlock()
	if sub.optionSession.connection != nil && !c.SessionCurrent(sub.optionSession) {
		conn.releaseMarketDataSlotAtEpoch(reqID, epoch)
		return nil
	}
	if conn != nil && conn.IsConnected() && reqID != 0 {
		if wire {
			return conn.releaseMarketDataLineForEpoch(ctx, reqID, epoch)
		}
		conn.releaseMarketDataSlotAtEpoch(reqID, epoch)
	}
	return nil
}

// RawOrder contains the broker-wire fields accepted by Connector order-write
// methods. Numeric price fields use the contract currency. Callers are
// responsible for supplying a broker-valid combination of order type, prices,
// quantity, time in force, account, and routing fields.
type RawOrder struct {
	ParentID int
	// AdaptivePriority requests IBKR Adaptive, never a plain-limit fallback.
	AdaptivePriority string
	OrderID          int
	ClientID         int
	PermID           int
	Action           string // BUY or SELL
	TotalQty         int
	OrderType        string // MKT, LMT, STP, etc.
	LmtPrice         float64
	LmtPriceSet      bool
	AuxPrice         float64 // Stop price for stop orders
	TrailStopPrice   float64
	TrailingPercent  float64
	LmtPriceOffset   float64
	TIF              string // Time in force: DAY, GTC, IOC, etc.
	TriggerMethod    int    // IBKR stop trigger method for stop/trailing orders
	Account          string
	OrderRef         string // Our internal order ID
	OutsideRth       bool   // Allow execution outside regular trading hours
	OpenClose        string // O=open, C=close
	// OcaGroup and OcaType place the order in an IBKR one-cancels-all
	// group (Order.proto ocaGroup=27, ocaType=30). OcaType is 1 (cancel the
	// others with block), 2 (reduce the others with block) or 3 (reduce
	// without block); a group needs a type and a type needs a group.
	OcaGroup string
	OcaType  int
	// Changes names the open order an explicit-ID send changes (its
	// permanent ID, account and reference); never sent on the wire. An ID
	// this process did not place is claimed below the session's order-ID
	// frontier only when the broker reported it on the bound socket
	// generation under this identity.
	Changes *OrderChangeIdentity
}

// SubmitOrder sends an unrestricted order through the active broker
// connection. Default builds return [ErrTradingDisabled] before transmission;
// builds with the "trading" tag enable the wire path. A successful return means
// the frame was sent, not that the broker accepted or filled the order.
func (c *Connector) SubmitOrder(contract *Contract, order *RawOrder) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.SubmitOrderForSession(binding, contract, order)
}

// SubmitOrderForSession sends an unrestricted order only on the exact
// Connector socket generation named by binding. The binding must have been
// captured from this Connector; reconnect or disconnect drift is rejected at
// allocator claim and again at the transport boundary before any wire write.
func (c *Connector) SubmitOrderForSession(binding ConnectorSessionBinding, contract *Contract, order *RawOrder) error {
	return c.SubmitOrderForSessionGuarded(context.Background(), binding, contract, order, nil)
}

// SubmitOrderForSessionGuarded carries caller cancellation and a final
// authority guard to the exact socket write. guard runs under the connection
// transport lock after pacing and epoch checks, immediately before any byte.
func (c *Connector) SubmitOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, order *RawOrder, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.submitOrderForSession(ctx, binding, contract, order, nil, guard)
}

// SubmitPaperOrder validates gate against the configured connection and sends
// an order to a paper account. It is available in default builds without
// enabling [Connector.SubmitOrder]. A successful return means the frame was
// sent, not that the broker accepted or filled the order.
func (c *Connector) SubmitPaperOrder(gate PaperOrderGate, contract *Contract, order *RawOrder) error {
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.SubmitPaperOrderForSession(binding, gate, contract, order)
}

// SubmitPaperOrderForSession validates gate and sends a paper order only on
// the exact Connector socket generation named by binding.
func (c *Connector) SubmitPaperOrderForSession(binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, order *RawOrder) error {
	return c.SubmitPaperOrderForSessionGuarded(context.Background(), binding, gate, contract, order, nil)
}

// SubmitPaperOrderForSessionGuarded is the paper-gated counterpart to
// SubmitOrderForSessionGuarded.
func (c *Connector) SubmitPaperOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, order *RawOrder, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	return c.submitOrderForSession(ctx, binding, contract, order, &gate, guard)
}

func (c *Connector) submitOrderForSession(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, order *RawOrder, paperGate *PaperOrderGate, guard func() error) error {
	if c == nil {
		return definitelyUnsent(fmt.Errorf("broker Connector is nil"))
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker order context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if contract == nil {
		return definitelyUnsent(fmt.Errorf("broker order contract is nil"))
	}
	if order == nil {
		return definitelyUnsent(fmt.Errorf("broker order is nil"))
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	if down, at := c.backendConnectivityDown(); down {
		return definitelyUnsent(fmt.Errorf("TWS reported IBKR backend connectivity lost at %s (code 1100) with no restore notice yet; refusing to transmit a broker order into a dead link", at.Format(time.RFC3339)))
	}
	conn := binding.connection

	ibkrOrder := rawIBKROrder(contract, order)

	// Bind the order id under the same coordination boundary used by the exact
	// historical request. Read-only requests keep their IDs; a colliding or
	// stale caller-supplied order is refused before local indexing or wire send.
	var claimEpoch uint64
	newOrder := true
	c.brokerIDNamespaceMu.Lock()
	if ibkrOrder.OrderID <= 0 {
		var err error
		ibkrOrder.OrderID, claimEpoch, err = c.nextDisjointOrderIDLockedForSession(binding)
		if err != nil {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(err)
		}
	} else {
		if c.feeRequestOwnsID(ibkrOrder.OrderID) {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(fmt.Errorf("%w: explicit order ID is owned by an active read-only request", ErrBrokerIDNamespaceConflict))
		}
		// Only an order this process placed is owned here: an ID it merely
		// changed (an earlier process's or another app's order) proves its
		// identity on every change (OrderChangeIdentity).
		owned := c.PlacedOrderID(ibkrOrder.OrderID)
		guard = conn.orderChangeWireGuard(ibkrOrder.OrderID, binding.epoch, order.Changes, owned, guard)
		var err error
		claimEpoch, newOrder, err = conn.claimOrderIDForForwardingAtEpochFresh(ibkrOrder.OrderID, owned, &binding.epoch, order.Changes)
		if err != nil {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(err)
		}
	}
	defer conn.discardOrderIDReservation(ibkrOrder.OrderID)
	c.orderIDHighWater = max(c.orderIDHighWater, ibkrOrder.OrderID)

	brokerID := strconv.Itoa(ibkrOrder.OrderID)
	localID := strings.TrimSpace(order.OrderRef)
	if localID == "" {
		localID = brokerID
	}
	now := time.Now()
	stopPrice := order.AuxPrice
	if order.TrailStopPrice != 0 {
		stopPrice = order.TrailStopPrice
	}
	coreOrder := &trackedOrder{
		ID:              localID,
		BrokerID:        brokerID,
		Symbol:          contract.Symbol,
		Side:            OrderSide(order.Action),
		Quantity:        float64(order.TotalQty),
		OrderType:       mapIBOrderType(order.OrderType),
		LimitPrice:      order.LmtPrice,
		StopPrice:       stopPrice,
		TimeInForce:     mapIBTimeInForce(order.TIF),
		Status:          OrderStatusPending,
		CreatedAt:       now,
		UpdatedAt:       now,
		AllowOutsideRth: order.OutsideRth,
	}

	c.orderMu.Lock()
	previousOrder, hadPreviousOrder := c.openOrders[localID]
	previousIndex, hadPreviousIndex := c.brokerOrderIndex[brokerID]
	c.openOrders[localID] = coreOrder
	c.brokerOrderIndex[brokerID] = localID
	c.orderMu.Unlock()
	c.brokerIDNamespaceMu.Unlock()

	// Place the order through the connection after local indexing so fast
	// broker callbacks and errors can be correlated with the journal.
	var err error
	if paperGate != nil {
		err = conn.placePaperOrderForEpochGuarded(ctx, *paperGate, ibkrOrder, claimEpoch, guard)
	} else {
		err = conn.placeOrderForEpochGuarded(ctx, ibkrOrder, claimEpoch, guard)
	}
	// Indexing a queued instruction is not placement authority. Retain it
	// only after a successful or uncertain write, never a definite non-send.
	if newOrder && (err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent) {
		c.orderMu.Lock()
		if c.placedOrderIDs == nil {
			c.placedOrderIDs = make(map[int]struct{})
		}
		c.placedOrderIDs[ibkrOrder.OrderID] = struct{}{}
		c.orderMu.Unlock()
	}
	if err != nil {
		if SendDispositionOf(err) == SendDispositionDefinitelyUnsent {
			c.orderMu.Lock()
			if hadPreviousOrder {
				c.openOrders[localID] = previousOrder
			} else {
				delete(c.openOrders, localID)
			}
			if hadPreviousIndex {
				c.brokerOrderIndex[brokerID] = previousIndex
			} else {
				delete(c.brokerOrderIndex, brokerID)
			}
			c.orderMu.Unlock()
		}
		// A possibly written instruction retains its exact positive ID and local
		// correlation so callbacks and a later safety cancel can still find it.
		order.OrderID = ibkrOrder.OrderID
		order.ClientID = ibkrOrder.ClientID
		order.PermID = ibkrOrder.PermID
		return fmt.Errorf("failed to place order: %w", err)
	}
	order.OrderID = ibkrOrder.OrderID
	order.ClientID = ibkrOrder.ClientID
	order.PermID = ibkrOrder.PermID

	if newBrokerID := strconv.Itoa(ibkrOrder.OrderID); newBrokerID != brokerID {
		c.orderMu.Lock()
		delete(c.brokerOrderIndex, brokerID)
		coreOrder.BrokerID = newBrokerID
		c.brokerOrderIndex[newBrokerID] = localID
		c.orderMu.Unlock()
	}

	c.logInfo("Order submitted: ID=%d, %s %s %d @ %.2f (TIF=%s, OutsideRth=%v)",
		ibkrOrder.OrderID, order.Action, contract.Symbol, order.TotalQty,
		order.LmtPrice, order.TIF, order.OutsideRth)

	return nil
}

func rawIBKROrder(contract *Contract, order *RawOrder) *IBKROrder {
	ibkrOrder := &IBKROrder{
		ParentID:         order.ParentID,
		AdaptivePriority: order.AdaptivePriority,
		OrderID:          order.OrderID,
		ClientID:         order.ClientID,
		PermID:           order.PermID,
		ConID:            contract.ConID,
		Symbol:           contract.Symbol,
		SecType:          contract.SecType,
		Expiry:           contract.Expiry,
		Strike:           contract.Strike,
		Right:            contract.Right,
		Multiplier:       multiplierToString(contract.Multiplier),
		Exchange:         contract.Exchange,
		PrimaryExch:      contract.PrimaryExch,
		Currency:         contract.Currency,
		LocalSymbol:      contract.LocalSymbol,
		TradingClass:     contract.TradingClass,
		SecIDType:        contract.SecIDType,
		SecID:            contract.SecID,
		ComboLegs:        append([]ComboLeg(nil), contract.ComboLegs...),
		BondRules:        cloneBondOrderRules(contract.BondRules),
		Action:           order.Action,
		TotalQty:         order.TotalQty,
		OrderType:        order.OrderType,
		LmtPrice:         order.LmtPrice,
		LmtPriceSet:      order.LmtPriceSet || strings.EqualFold(order.OrderType, "LMT"),
		AuxPrice:         order.AuxPrice,
		TrailStopPrice:   order.TrailStopPrice,
		TrailingPercent:  order.TrailingPercent,
		LmtPriceOffset:   order.LmtPriceOffset,
		TIF:              order.TIF,
		TriggerMethod:    order.TriggerMethod,
		OrderRef:         order.OrderRef,
		OutsideRth:       order.OutsideRth,
		OcaGroup:         strings.TrimSpace(order.OcaGroup),
		OcaType:          order.OcaType,
		Account:          order.Account,
		Transmit:         true,
		OpenClose:        strings.ToUpper(strings.TrimSpace(order.OpenClose)),
		Origin:           0,
	}
	if ibkrOrder.OpenClose == "" {
		ibkrOrder.OpenClose = "O"
	}

	return ibkrOrder
}

// ReserveOrderID claims the next broker order ID without submitting an order.
// Default builds return [ErrTradingDisabled]. The ID is consumed locally and
// should be passed to a later [Connector.SubmitOrder] call.
func (c *Connector) ReserveOrderID() (int, error) {
	if !tradingEnabled {
		return 0, ErrTradingDisabled
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	return c.ReserveOrderIDForSession(binding)
}

// ReserveOrderIDForSession claims the next broker order ID from the exact
// socket generation named by binding. The reservation remains tied to that
// epoch and cannot authorize a later-session submission.
func (c *Connector) ReserveOrderIDForSession(binding ConnectorSessionBinding) (int, error) {
	if !tradingEnabled {
		return 0, ErrTradingDisabled
	}
	if !c.SessionCurrent(binding) {
		return 0, fmt.Errorf("broker session binding is not current for this Connector")
	}
	c.brokerIDNamespaceMu.Lock()
	id, _, err := c.nextDisjointOrderIDLockedForSession(binding)
	if err != nil {
		c.brokerIDNamespaceMu.Unlock()
		return 0, err
	}
	c.orderIDHighWater = max(c.orderIDHighWater, id)
	c.brokerIDNamespaceMu.Unlock()
	return id, nil
}

func (c *Connector) nextDisjointOrderIDLockedForSession(binding ConnectorSessionBinding) (int, uint64, error) {
	for {
		id, epoch, err := binding.connection.reserveNextOrderIDForEpoch(binding.epoch)
		if err != nil {
			return 0, epoch, err
		}
		if !c.feeRequestOwnsID(id) {
			return id, epoch, nil
		}
		binding.connection.discardOrderIDReservation(id)
	}
}

func (c *Connector) nextDisjointOrderIDLocked(conn *Connection) (int, uint64, error) {
	for {
		id, epoch, err := conn.reserveNextOrderID()
		if err != nil {
			return 0, epoch, err
		}
		if !c.feeRequestOwnsID(id) {
			return id, epoch, nil
		}
		// The shared frontier remains consumed, but a skipped read-owned ID
		// must not retain order-reservation provenance that could authorize a
		// later explicit claim.
		conn.discardOrderIDReservation(id)
	}
}

func (c *Connector) feeRequestOwnsID(id int) bool {
	if id <= 0 {
		return false
	}
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	request := c.historicalReqs[id]
	return c.historicalRouteReqs[id] != nil || (request != nil && request.requestOwnsNoticeCollision)
}

type orderLifecycleHandlerEntry struct {
	legacy  func(OrderLifecycleEvent)
	receipt func(OrderLifecycleReceipt)
}

// RegisterOrderLifecycleHandler appends a compatibility callback for broker
// order lifecycle messages. Callbacks run synchronously in registration order
// and must return quickly. A nil Connector or handler is ignored.
func (c *Connector) RegisterOrderLifecycleHandler(handler func(OrderLifecycleEvent)) {
	if c == nil || handler == nil {
		return
	}
	c.orderLifecycleMu.Lock()
	c.orderLifecycle = append(c.orderLifecycle, orderLifecycleHandlerEntry{legacy: handler})
	c.orderLifecycleMu.Unlock()
}

// RegisterOrderLifecycleReceiptHandler appends a callback that receives the
// exact socket-session receipt for every event.
func (c *Connector) RegisterOrderLifecycleReceiptHandler(handler func(OrderLifecycleReceipt)) {
	if c == nil || handler == nil {
		return
	}
	c.orderLifecycleMu.Lock()
	c.orderLifecycle = append(c.orderLifecycle, orderLifecycleHandlerEntry{receipt: handler})
	c.orderLifecycleMu.Unlock()
}

// OrderLifecycleGeneration returns the current connection-local order-event
// frontier without issuing a broker request. Zero means no accepted lifecycle
// callback has been observed by this Connector.
func (c *Connector) OrderLifecycleGeneration() uint64 {
	if c == nil {
		return 0
	}
	return c.orderLifecycleGeneration.Load()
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

func multiplierToString(mult int) string {
	if mult <= 0 {
		return ""
	}
	return strconv.Itoa(mult)
}

// CancelOrder sends a cancellation for broker orderID. Default builds return
// [ErrTradingDisabled]. A successful return means the cancellation frame was
// sent, not that the broker confirmed the order cancelled.
func (c *Connector) CancelOrder(orderID int) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.CancelOrderForSession(binding, orderID)
}

// CancelOrderForSession sends a cancellation only on the exact Connector
// socket generation named by binding.
func (c *Connector) CancelOrderForSession(binding ConnectorSessionBinding, orderID int) error {
	return c.CancelOrderForSessionGuarded(context.Background(), binding, orderID, nil)
}

// CancelOrderForSessionGuarded carries caller cancellation and a final
// authority guard to the exact cancel frame.
func (c *Connector) CancelOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, orderID int, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	err := binding.connection.cancelOrderForEpochGuarded(ctx, orderID, binding.epoch, guard)
	if err != nil {
		return fmt.Errorf("failed to cancel order: %w", err)
	}

	c.logInfo("Order cancel request sent for ID: %d", orderID)

	return nil
}

// CancelPaperOrder validates gate against the configured connection and sends
// a cancellation for broker orderID in a paper account. A successful return
// means the frame was sent, not that the broker confirmed cancellation.
func (c *Connector) CancelPaperOrder(gate PaperOrderGate, orderID int) error {
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.CancelPaperOrderForSession(binding, gate, orderID)
}

// CancelPaperOrderForSession validates gate and sends a paper cancellation
// only on the exact Connector socket generation named by binding.
func (c *Connector) CancelPaperOrderForSession(binding ConnectorSessionBinding, gate PaperOrderGate, orderID int) error {
	return c.CancelPaperOrderForSessionGuarded(context.Background(), binding, gate, orderID, nil)
}

// CancelPaperOrderForSessionGuarded is the paper-gated counterpart to
// CancelOrderForSessionGuarded.
func (c *Connector) CancelPaperOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, orderID int, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	if err := binding.connection.cancelPaperOrderForEpochGuarded(ctx, gate, orderID, binding.epoch, guard); err != nil {
		return fmt.Errorf("failed to cancel order: %w", err)
	}
	c.logInfo("Paper order cancel request sent for ID: %d", orderID)
	return nil
}

func (c *Connector) seedContractCacheFromPositions(positions map[string]*RawPosition) {
	if len(positions) == 0 {
		return
	}

	hints := make(map[string]ContractDetailsLite, len(positions))
	for _, pos := range positions {
		if pos == nil {
			continue
		}
		if isZeroValueStockPosition(pos) {
			continue
		}
		contract := pos.Contract
		if contract.ConID == 0 {
			continue
		}
		// Only seed bare-symbol cache entries from stock positions. The
		// cache is indexed by the underlying ticker (e.g. "SPY") and is
		// later read by prepareContract when resolving stock quote
		// requests; if a held option (`SPY 700P 2026-06-18`, secType=OPT)
		// is allowed to seed under the bare key, prepareContract picks
		// up the option's ConID and `quote SPY` returns the option's
		// pricing instead of the ETF's. Filter to STK only.
		if !strings.EqualFold(contract.SecType, "STK") {
			continue
		}
		symbol := strings.ToUpper(strings.TrimSpace(contract.Symbol))
		if symbol == "" {
			continue
		}

		detail := ContractDetailsLite{
			Symbol:       symbol,
			Exchange:     strings.TrimSpace(contract.Exchange),
			PrimaryExch:  strings.TrimSpace(contract.PrimaryExch),
			ConID:        contract.ConID,
			LocalSymbol:  strings.TrimSpace(contract.LocalSymbol),
			TradingClass: strings.TrimSpace(contract.TradingClass),
		}

		if existing, ok := hints[symbol]; ok {
			hints[symbol] = mergeContractDetailsLite(existing, detail)
		} else {
			hints[symbol] = detail
		}
	}

	if len(hints) == 0 {
		return
	}

	c.contractMu.Lock()
	for symbol, hint := range hints {
		if cached, ok := c.contractCache[symbol]; ok {
			c.contractCache[symbol] = mergeContractDetailsLite(cached, hint)
		} else {
			c.contractCache[symbol] = hint
		}
	}
	c.contractMu.Unlock()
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

func (c *Connector) subscribeOption(ctx context.Context, underlying, tradingClass, expiryYMD string, strike float64, right string) (string, int, error) {
	if !c.isConnected() {
		return "", 0, ErrIBKRUnavailable
	}
	upperUnderlying := strings.ToUpper(underlying)
	upperClass := strings.ToUpper(strings.TrimSpace(tradingClass))
	if upperClass == "" {
		upperClass = upperUnderlying
	}
	key := optionMarketDataKeyForClass(upperUnderlying, upperClass, expiryYMD, right, strike)

	contract := Contract{
		Symbol:       upperUnderlying,
		SecType:      "OPT",
		Exchange:     "SMART",
		PrimaryExch:  optionUnderlyingPrimaryExchangeHint(upperUnderlying),
		Currency:     "USD",
		Expiry:       expiryYMD,
		Strike:       strike,
		Right:        strings.ToUpper(right),
		Multiplier:   100,
		TradingClass: upperClass,
	}

	binding, ready := c.CaptureSession()
	if !ready {
		return "", 0, ErrIBKRUnavailable
	}
	conn := binding.connection

	if conn.applyCachedOptionContract(&contract) {
		normalizeResolvedOptionMarketDataContract(&contract)
	} else {
		// Index options and other non-direct paths still resolve ConID before
		// reqMktData. SPX/SPXW in particular needs this cache-backed path to
		// preserve its classed contract identity.
		if err := conn.resolveOptionContract(ctx, &contract, 5*time.Second); err != nil {
			return "", 0, fmt.Errorf("resolve option %s %s %.2f%s: %w",
				contract.Symbol, contract.Expiry, contract.Strike, contract.Right, err)
		}
		normalizeResolvedOptionMarketDataContract(&contract)
	}

	// Generic ticks mirror RequestOptionsMarketData: 100=opt volume,
	// 101=opt open interest, 104=hist vol, 106=opt implied vol. For
	// individual OPT subscriptions the canonical per-strike IV source
	// is the OPTION_COMPUTATION model tick (msg 21, tickType 13) which
	// handleOptionComputation routes into optIV[OPRA_key] — readable
	// via OptionIV; 106 is documented for STK/IND (the 30-day
	// chain-averaged IV of the underlying) and is not reliably
	// delivered for option contracts, so callers must not depend on
	// subscriptions[…].IV for per-strike values. We still ask for 106
	// because it's harmless and the gateway occasionally fills it on
	// recently-traded contracts, but OptionIV is the source of truth.
	// OI ticks can be one-shot and arrive immediately after reqMktData.
	// Register the reqID before the wire send so ticks 27/28 cannot race
	// ahead of the connector routing maps.
	reqID, err := conn.requestMarketDataWithContractForEpoch(ctx, contract, OptionSubscriptionGenericTicks, false, false, binding.epoch, func(reqID int) func() {
		subscriptionRight := strings.ToUpper(strings.TrimSpace(contract.Right))
		if subscriptionRight != "" {
			subscriptionRight = subscriptionRight[:1]
		}
		c.subMu.Lock()
		c.reqIDMap[reqID] = key
		c.subscriptions[key] = &Subscription{
			Symbol:        key,
			Right:         subscriptionRight,
			ReqID:         reqID,
			LastTime:      time.Now(),
			RejectCh:      make(chan SubscriptionRejection, 1),
			optionReaders: 1, optionSession: binding, SessionEpoch: binding.epoch,
		}
		c.subMu.Unlock()
		// Route option-computation ticks (msg 21, live types 10/11/13 and
		// delayed types 80/81/83) for this
		// reqID into optIV / optQuoteMid keyed by the OPRA chain key. This is the
		// same handler path SubscribeOptionIV uses for ATM IV; per-strike chain
		// renders just need a different key so multiple strikes coexist.
		c.optMu.Lock()
		// A new wire request must prove its own observation. Cache values survive
		// ordinary unsubscribe so other readers can inspect the last row, but
		// reusing them here would let a fresh gamma fan-out accept yesterday's
		// model tick before this reqID produced anything.
		delete(c.optIV, key)
		delete(c.optIVDataType, key)
		delete(c.optQuoteBid, key)
		delete(c.optQuoteAsk, key)
		delete(c.optPrevClose, key)
		delete(c.optGreeks, key)
		delete(c.optGreeksSeen, key)
		delete(c.optUnderlyingPx, key)
		c.optReqIDs[reqID] = key
		c.optMu.Unlock()
		return func() {
			c.removePreparedOptionSubscription(key, reqID)
		}
	})
	if err != nil {
		return "", 0, err
	}
	return key, reqID, nil
}

func (c *Connector) removePreparedOptionSubscription(key string, reqID int) {
	c.subMu.Lock()
	if c.reqIDMap[reqID] == key {
		delete(c.reqIDMap, reqID)
	}
	if sub, ok := c.subscriptions[key]; ok && sub.ReqID == reqID {
		delete(c.subscriptions, key)
	}
	c.subMu.Unlock()
	c.optMu.Lock()
	if c.optReqIDs[reqID] == key {
		delete(c.optReqIDs, reqID)
	}
	c.optMu.Unlock()
}

// OptionMarketDataKey returns the normalized in-memory cache key used for an
// option line: the upper-cased underlying, the last six digits of expiryYMD
// (dashes ignored), the right, and the strike in its shortest decimal form.
// Whole-dollar strikes read as before ("100"); a fractional strike keeps its
// decimals ("102.5"), so it never shares a line with a whole-dollar neighbour.
func OptionMarketDataKey(underlying, expiryYMD, right string, strike float64) string {
	upperUnderlying := strings.ToUpper(strings.TrimSpace(underlying))
	upperRight := strings.ToUpper(strings.TrimSpace(right))
	expiryKey := strings.ReplaceAll(strings.TrimSpace(expiryYMD), "-", "")
	if len(expiryKey) > 6 {
		expiryKey = expiryKey[len(expiryKey)-6:]
	}
	// Rounding to 1e-4 first absorbs binary noise in a strike parsed or
	// computed from a decimal, so one listed strike always maps to one key.
	return upperUnderlying + "_" + expiryKey + upperRight + strconv.FormatFloat(math.Round(strike*1e4)/1e4, 'f', -1, 64)
}

func optionMarketDataKeyForClass(underlying, tradingClass, expiryYMD, right string, strike float64) string {
	base := OptionMarketDataKey(underlying, expiryYMD, right, strike)
	upperUnderlying := strings.ToUpper(strings.TrimSpace(underlying))
	upperClass := strings.ToUpper(strings.TrimSpace(tradingClass))
	if upperClass == "" || upperClass == upperUnderlying {
		return base
	}
	return upperUnderlying + "_" + upperClass + strings.TrimPrefix(base, upperUnderlying)
}

// PrewarmOptionChain resolves and caches option contracts for each expiry in a
// symbol and trading-class pair. It returns one result per expiry with cache
// counts, duration, and any error. The call returns nil when disconnected; ctx
// and timeout bound the underlying bulk requests. Later [Connector.SubscribeOption]
// calls can reuse the resolved contract identities.
func (c *Connector) PrewarmOptionChain(
	ctx context.Context,
	symbol string,
	expiries []string,
	tradingClass string,
	timeout time.Duration,
) []PrewarmOptionChainResult {
	if !c.isConnected() {
		return nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil
	}
	return conn.PrewarmOptionChain(ctx, symbol, expiries, tradingClass, timeout)
}

// RequestAccountUpdates starts the singleton streaming account and portfolio
// subscription used by [Connector.CachedPositions]. Pass an empty or aggregate
// account value to resolve a concrete managed account from the connection.
//
// Aggregate values ("All", comma-separated managedAccounts lists) are not
// account codes — TWS rejects them with error 321 and the portfolio stream
// never starts. They are reduced to a concrete code (or to "", which TWS
// resolves itself for single-account logins) before hitting the wire.
func (c *Connector) RequestAccountUpdates(account string) error {
	if !c.isConnected() {
		return ErrIBKRUnavailable
	}
	if !accountCodeConcrete(account) {
		account = c.conn.GetAccountCode()
	}
	if !accountCodeConcrete(account) {
		account = firstConcreteAccountCode(account)
	}
	now := c.acctUpdatesClock()
	c.acctUpdatesMu.Lock()
	c.acctUpdatesLastAt = now
	c.acctUpdatesAccount = account
	c.acctUpdatesMu.Unlock()
	return c.conn.RequestAccountUpdates(account)
}

// resubscribeAccountUpdates ends and re-issues the subscription with the
// account the stream is already bound to. The self-heal paths must not pass
// "": on a multi-account login that resolves through the raw managedAccounts
// list to the operator's pinned account and makes the pinned account's own
// frames look foreign.
//
// A scope conflict starts a fresh generation; every other repair keeps a
// same-session generation still staging (see Connection.RefreshAccountUpdates).
func (c *Connector) resubscribeAccountUpdates(reason accountUpdatesRepair) error {
	c.acctUpdatesMu.Lock()
	account := c.acctUpdatesAccount
	c.acctUpdatesMu.Unlock()
	if !accountCodeConcrete(account) || !c.isConnected() {
		return c.RequestAccountUpdates(account)
	}
	return c.conn.RefreshAccountUpdates(account, reason == repairScopeConflict)
}

// acctUpdatesResubscribeThrottle bounds the dead-stream self-heal below to
// one resubscribe attempt per window, counted from the last subscribe.
const acctUpdatesResubscribeThrottle = 30 * time.Second

// portfolioHeldWarnAfter is how long the repair below may run before the hold
// is reported with what was sent and what came back; portfolioHeldWarnEvery
// repeats the report while the hold lasts. The book held silently for seven
// minutes before the open on 2026-11-24 and for 3h40m on 2026-11-21: a hold
// of the whole book is said within a minute and again until it ends. The
// daemon redials a session whose book stays held (see PortfolioHold).
const (
	portfolioHeldWarnAfter = time.Minute
	portfolioHeldWarnEvery = 5 * time.Minute
)

// SetAccountUpdatesClock sets the clock the account-updates repair is paced
// on (acctUpdatesResubscribeThrottle) and its held episode is stamped with;
// nil, the default, is the wall clock. Set it before the connector starts.
// Canary's simulated daemon sets the simulator's clock, so a scenario lets
// the repair's 30 seconds pass instead of waiting them out.
func (c *Connector) SetAccountUpdatesClock(now func() time.Time) {
	c.acctUpdatesNow = now
}

func (c *Connector) acctUpdatesClock() time.Time {
	if c.acctUpdatesNow != nil {
		return c.acctUpdatesNow()
	}
	return time.Now()
}

// accountUpdatesRepair names why a positions read asks for a fresh
// account-updates subscription.
type accountUpdatesRepair uint8

const (
	// repairEmptyCache: the cache is empty although the account summary
	// reports gross position value. The TWS account-updates stream
	// occasionally fails to start after a rapid reconnect while quotes and
	// the account summary flow normally; a flat account never triggers.
	repairEmptyCache accountUpdatesRepair = iota
	// repairScopeConflict: a rejected foreign-account frame latched the
	// stream. Retained rows remain context only until a new, account-scoped
	// subscription completes.
	repairScopeConflict
	// repairShortDownload: the end marker closed a generation that does not
	// account for the stream's gross position value. A fresh download
	// replaces the staged rows once TWS has loaded the whole account.
	repairShortDownload
)

// maybeResubscribeAccountUpdates re-issues the account+portfolio stream
// subscription for an empty cache; see repairEmptyCache.
func (c *Connector) maybeResubscribeAccountUpdates() {
	c.maybeResubscribeAccountUpdatesForReason(repairEmptyCache)
}

func (c *Connector) maybeResubscribeAccountUpdatesForReason(reason accountUpdatesRepair) {
	if !c.isConnected() {
		return
	}
	if reason == repairEmptyCache && !accountSummaryShowsPositions(c.conn.GetAccountSummary()) {
		return
	}
	now := c.acctUpdatesClock()
	c.acctUpdatesMu.Lock()
	if now.Sub(c.acctUpdatesLastAt) < acctUpdatesResubscribeThrottle {
		c.acctUpdatesMu.Unlock()
		return
	}
	c.acctUpdatesLastAt = now
	held := &c.acctUpdatesHeld
	first := held.since.IsZero()
	if first {
		*held = portfolioHeldEpisode{since: now, wire: c.conn.portfolioWireCounts()}
	}
	held.repairs++
	c.acctUpdatesMu.Unlock()
	logf := ibkrLogger.Debugf
	if first {
		logf = ibkrLogger.Warnf
	}
	switch reason {
	case repairScopeConflict:
		logf("portfolio stream account scope conflicted; resubscribing account updates")
	case repairShortDownload:
		logf("portfolio download does not account for gross position value; resubscribing account updates")
	default:
		logf("positions cache empty while account summary shows gross position value; resubscribing account updates")
	}
	c.noteHeldPortfolioRepair(now, c.resubscribeAccountUpdates(reason))
}

// portfolioHeldEpisode is one stretch of account-updates repairs, from the
// first resubscribe until a positions read sees a completed download. Its
// first repair warns and the rest log at debug; the hold is reported at
// portfolioHeldWarnAfter and every portfolioHeldWarnEvery after, with the
// evidence that tells a subscribe that never left from a Gateway that sent
// nothing back.
type portfolioHeldEpisode struct {
	since      time.Time
	repairs    int
	sendErrors int
	lastErr    error
	wire       portfolioWireCounts // as the first repair was sent
	reportedAt time.Time
}

// PortfolioHold is a held book: the account summary reports positions while
// the portfolio download does not account for them, and the connector has
// been repairing the stream since Since. The rows are not served as the book
// meanwhile.
type PortfolioHold struct {
	Since   time.Time
	Repairs int
}

// PortfolioHold reports the current session's held book, if any.
func (c *Connector) PortfolioHold() (PortfolioHold, bool) {
	if c == nil {
		return PortfolioHold{}, false
	}
	c.acctUpdatesMu.Lock()
	defer c.acctUpdatesMu.Unlock()
	held := c.acctUpdatesHeld
	if held.since.IsZero() {
		return PortfolioHold{}, false
	}
	return PortfolioHold{Since: held.since, Repairs: held.repairs}, true
}

func (c *Connector) noteHeldPortfolioRepair(now time.Time, err error) {
	c.acctUpdatesMu.Lock()
	held := &c.acctUpdatesHeld
	if held.since.IsZero() {
		c.acctUpdatesMu.Unlock()
		return // a new session reset the episode meanwhile
	}
	if err != nil {
		held.sendErrors++
		held.lastErr = err
	}
	due := now.Sub(held.since) >= portfolioHeldWarnAfter
	if !held.reportedAt.IsZero() {
		due = now.Sub(held.reportedAt) >= portfolioHeldWarnEvery
	}
	if !due {
		c.acctUpdatesMu.Unlock()
		return
	}
	held.reportedAt = now
	ep := *held
	c.acctUpdatesMu.Unlock()
	wire := c.conn.portfolioWireCounts().since(ep.wire)
	lastErr := ""
	if ep.lastErr != nil {
		lastErr = fmt.Sprintf(" (last: %v)", ep.lastErr)
	}
	hint := ""
	switch {
	case ep.sendErrors == ep.repairs:
		hint = "; none of the resubscribes reached IBKR"
	case wire.rowsAccepted == 0 && wire.rowsDropped == 0:
		hint = "; TWS is not sending the portfolio, so check it for an open dialog or restart it"
	}
	coverage := ""
	if share, ok := c.conn.stagedPortfolioCoverage(); ok {
		coverage = fmt.Sprintf("; staged rows cover %.0f%% of gross position value", share*100)
	}
	ibkrLogger.Warnf("Portfolio book held as not current for %s: %d resubscribes sent, %d failed to send%s; since the first, IBKR sent %d portfolio rows for this account (%d dropped for another account) and %d download end markers%s%s",
		now.Sub(ep.since).Round(time.Second), ep.repairs, ep.sendErrors, lastErr,
		wire.rowsAccepted, wire.rowsDropped, wire.endMarkers, coverage, hint)
}

// endHeldPortfolioEpisode closes the episode once a read sees a completed
// download. The recovery warns only when the hold itself was reported.
func (c *Connector) endHeldPortfolioEpisode(health PortfolioStreamHealth) {
	if health.InitialCompletedAt.IsZero() {
		return
	}
	c.acctUpdatesMu.Lock()
	ep := c.acctUpdatesHeld
	if ep.since.IsZero() {
		c.acctUpdatesMu.Unlock()
		return
	}
	c.acctUpdatesHeld = portfolioHeldEpisode{}
	c.acctUpdatesMu.Unlock()
	logf := ibkrLogger.Infof
	if !ep.reportedAt.IsZero() {
		logf = ibkrLogger.Warnf
	}
	logf("Portfolio book current again after %s; %d resubscribes sent during the hold",
		c.acctUpdatesClock().Sub(ep.since).Round(time.Second), ep.repairs)
}

// accountSummaryShowsPositions reports whether any GrossPositionValue
// entry in the summary map (keys may carry a currency suffix, e.g.
// "GrossPositionValue_EUR") parses to a positive value.
func accountSummaryShowsPositions(summary map[string]string) bool {
	for key, raw := range summary {
		if key != "GrossPositionValue" && !strings.HasPrefix(key, "GrossPositionValue_") {
			continue
		}
		if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && v > 0 {
			return true
		}
	}
	return false
}

// CachedPositions returns the latest filtered portfolio cache without issuing
// a positions request. The returned slice is detached, but its [RawPosition]
// pointers refer to cached rows and must be treated as read-only. Zero-quantity
// rows and stock placeholders with ConID zero are omitted. A disconnected
// Connector returns nil, nil; freshness is not implied by a non-empty result.
func (c *Connector) CachedPositions() ([]*RawPosition, error) {
	if !c.isConnected() {
		return nil, nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, nil
	}
	ibkrPositions := conn.GetPositions()
	result := c.filteredCachedPositions(ibkrPositions)
	if len(result) == 0 {
		// Self-heal a dead portfolio stream behind the read: consumers
		// poll this path constantly, so a failed account-updates
		// subscription recovers within a poll cycle.
		c.maybeResubscribeAccountUpdates()
	}
	return result, nil
}

// CachedPositionsWithHealth returns the same read-only cached rows as
// [Connector.CachedPositions] together with the latest stream completion and
// heartbeat receipts. It performs no positions snapshot request; a typed
// account-scope conflict may trigger the throttled stream resubscribe behind
// the read. A disconnected Connector returns nil rows, zero health, and a nil
// error.
func (c *Connector) CachedPositionsWithHealth() ([]*RawPosition, PortfolioStreamHealth, error) {
	if !c.isConnected() {
		return nil, PortfolioStreamHealth{}, nil
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return nil, PortfolioStreamHealth{}, nil
	}
	ibkrPositions, health := conn.GetPositionsWithPortfolioHealth()
	result := c.filteredCachedPositions(ibkrPositions)
	switch {
	case !health.ScopeConflictAt.IsZero() || !health.InvalidPayloadAt.IsZero():
		c.maybeResubscribeAccountUpdatesForReason(repairScopeConflict)
	case !health.DownloadShortAt.IsZero():
		c.maybeResubscribeAccountUpdatesForReason(repairShortDownload)
	case len(result) == 0 && accountSummaryShowsPositions(conn.GetAccountSummary()):
		c.maybeResubscribeAccountUpdates()
	default:
		c.endHeldPortfolioEpisode(health)
		return result, health, nil
	}
	// Rows and receipt must come from one capture: a download that completes
	// between two reads would otherwise label the older rows current.
	ibkrPositions, health = conn.GetPositionsWithPortfolioHealth()
	c.endHeldPortfolioEpisode(health)
	return c.filteredCachedPositions(ibkrPositions), health, nil
}

func (c *Connector) filteredCachedPositions(ibkrPositions map[string]*RawPosition) []*RawPosition {
	c.seedContractCacheFromPositions(ibkrPositions)
	result := make([]*RawPosition, 0, len(ibkrPositions))
	for _, pos := range ibkrPositions {
		if pos == nil {
			continue
		}
		if pos.Position == 0 {
			continue
		}
		if pos.Contract.SecType == "STK" && pos.Contract.ConID == 0 {
			continue
		}
		// Inactive marks never hide a held row: for a true delisting the
		// row is zero-value and stays visible anyway, so a mark-based skip
		// here fired almost exclusively on FALSE marks — silently hiding
		// healthy holdings during gateway-wide degradation (2026-07-08).
		// A possibly-stale price beats a vanished position.
		result = append(result, pos)
	}
	return result
}

func isZeroValueStockPosition(pos *RawPosition) bool {
	if pos == nil || !strings.EqualFold(pos.Contract.SecType, "STK") {
		return false
	}
	if pos.Position == 0 {
		return false
	}
	return pos.MarketPrice <= 0 && math.Abs(pos.MarketValue) < 1e-9
}

// RefreshPositions captures the ready broker session and requests a completed,
// isolated positions snapshot within timeout.
func (c *Connector) RefreshPositions(timeout time.Duration) ([]*RawPosition, error) {
	binding, ok := c.CaptureSession()
	if !ok {
		return nil, ErrIBKRUnavailable
	}
	return c.RefreshPositionsForSession(context.Background(), binding, timeout)
}

// lockPositionsRefresh takes the one snapshot's turn, waiting for the snapshot
// in progress within the caller's budget and deadline. Only one subscription
// runs at a time, but several readers are normal: Reduce risk prices its choices
// at once, and refusing all but the first left its cards unpriced on any day
// with fills on held contracts.
func (c *Connector) lockPositionsRefresh(ctx context.Context, timeout time.Duration) error {
	if c.positionsRefreshMu.TryLock() {
		return nil
	}
	limit := time.NewTimer(timeout)
	defer limit.Stop()
	poll := time.NewTicker(positionsRefreshPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return fmt.Errorf("another positions snapshot is in progress")
		case <-poll.C:
			if c.positionsRefreshMu.TryLock() {
				return nil
			}
		}
	}
}

// positionsRefreshPoll is how often a waiting snapshot looks for its turn.
const positionsRefreshPoll = 20 * time.Millisecond

// RefreshPositionsForSession uses a correlated positions subscription on the
// captured session. reqPositions has no request ID and cannot distinguish
// queued updates from a retired subscription from a fresh initial snapshot.
// The subscription is canceled after completion or timeout, and rows never
// update the streaming portfolio projection.
func (c *Connector) RefreshPositionsForSession(ctx context.Context, binding ConnectorSessionBinding, timeout time.Duration) (rows []*RawPosition, resultErr error) {
	if ctx == nil || !c.SessionCurrent(binding) {
		return nil, ErrIBKRUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("positions snapshot timeout must be positive")
	}
	if err := c.lockPositionsRefresh(ctx, timeout); err != nil {
		return nil, err
	}
	defer c.positionsRefreshMu.Unlock()
	if c.positionsRefreshUncancelled == binding {
		return nil, fmt.Errorf("prior positions subscription cancellation is unconfirmed")
	}
	conn := binding.connection
	// The current negotiated maximum is 203. Position Multi remains legacy
	// on these sessions; account protobuf begins at 207.
	if version := conn.ServerVersion(); version < 103 || version >= 207 {
		return nil, fmt.Errorf("positions snapshot protocol is unsupported")
	}
	expected := accountSummaryExpectedAccount(conn)
	if !expected.valid() {
		return nil, ErrAccountSummaryScopeConflict
	}
	guard := func() error {
		if !c.SessionCurrent(binding) {
			return ErrIBKRUnavailable
		}
		if !expected.equal(accountSummaryExpectedAccount(conn)) {
			return ErrAccountSummaryScopeConflict
		}
		return nil
	}
	reqID, _, err := conn.reserveNextRequestIDForEpoch(binding.epoch)
	if err != nil {
		return nil, err
	}
	defer conn.discardRequestIDReservation(reqID)
	if _, err := conn.claimRequestIDForEpoch(reqID, binding.epoch); err != nil {
		return nil, err
	}
	var mu sync.Mutex
	terminal := false
	positions := make(map[int]*RawPosition)
	done := make(chan error, 1)
	finish := func(err error) {
		if !terminal {
			terminal = true
			done <- err
		}
	}
	rowHandler := conn.RegisterHandlerAtEpoch(msgPositionMulti, func(fields []string, epoch uint64) {
		if epoch != binding.epoch || len(fields) < 3 || fields[2] != strconv.Itoa(reqID) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if terminal {
			return
		}
		row, err := parsePositionMultiSnapshotRow(fields, string(expected))
		if err != nil {
			finish(err)
			return
		}
		if row.Position == 0 {
			delete(positions, row.Contract.ConID)
		} else {
			positions[row.Contract.ConID] = row
		}
	})
	endHandler := conn.RegisterHandlerAtEpoch(msgPositionMultiEnd, func(fields []string, epoch uint64) {
		if epoch != binding.epoch || len(fields) < 3 || fields[2] != strconv.Itoa(reqID) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if fields[1] != "1" || (len(fields) != 3 && (len(fields) != 4 || fields[3] != "")) {
			finish(fmt.Errorf("malformed positions snapshot end"))
			return
		}
		finish(nil)
	})
	defer conn.UnregisterHandler(msgPositionMulti, rowHandler)
	defer conn.UnregisterHandler(msgPositionMultiEnd, endHandler)
	sentPossible := false
	defer func() {
		mu.Lock()
		terminal = true
		mu.Unlock()
		if !sentPossible {
			return
		}
		// Cancellation needs its own bounded cleanup even when the reader's
		// context expired. The caller's budget also bounds this cleanup.
		cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()
		err := conn.sendMessageWithTypeContextForEpochGuarded(cancelCtx, conn.encodeMsg(cancelPositionsMulti, 1, reqID), RequestTypeGeneral, binding.epoch, true, guard)
		if err != nil {
			c.positionsRefreshUncancelled = binding
			rows, resultErr = nil, fmt.Errorf("cancel positions subscription: %w", err)
		} else {
			c.positionsRefreshUncancelled = ConnectorSessionBinding{}
		}
		if err := guard(); err != nil {
			rows, resultErr = nil, err
		}
	}()
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = conn.sendMessageWithTypeContextForEpochGuarded(readCtx, conn.encodeMsg(reqPositionsMulti, 1, reqID, string(expected), ""), RequestTypeGeneral, binding.epoch, true, guard)
	sentPossible = err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent
	if err != nil {
		return nil, err
	}
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
	case <-readCtx.Done():
		return nil, fmt.Errorf("waiting for positions snapshot: %w", readCtx.Err())
	}
	if err := readCtx.Err(); err != nil {
		return nil, err
	}
	if err := guard(); err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	rows = make([]*RawPosition, 0, len(positions))
	for _, row := range positions {
		rows = append(rows, row)
	}
	return rows, nil
}

// registerHandlers sets up message handlers for IBKR responses.
// We keep handlers simple and thread-safe, and register them before any
// subscriptions so early messages (e.g., farm notices, nextValidId) are handled.
func (c *Connector) registerHandlers(conn *Connection) {
	if conn == nil {
		return
	}

	// Debug, not info: this fires once per Connection object, and the daemon
	// builds one per connect attempt — 4,191 of them on 2026-07-30 against 12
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

// handleTickPrice processes tick price updates.
// Accepts [msgID, version, reqID, tickType, price, ...] and updates the
// associated subscription (bid/ask/last) and freshness timestamp.
func (c *Connector) handleTickPrice(fields []string) {
	if len(fields) < 4 {
		return
	}

	// Format: [msgID, version, reqID, tickType, price, ...]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	priceStr := strings.TrimSpace(fields[4])
	// Parse reqID with validation. strconv.Atoi is ~10× cheaper than
	// fmt.Sscanf on this per-tick hot path (no reflection, no format
	// machinery) — the field is a small ASCII integer.
	reqID, err := strconv.Atoi(reqIDStr)
	if err != nil || reqID == 0 {
		marketDataLogger.Warnf("Invalid reqID in tick price: %q (error: %v)", reqIDStr, err)
		return
	}

	// Find the symbol for this request ID
	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()

	// Parse tickType with validation
	tickType, err := strconv.Atoi(tickTypeStr)
	if err != nil {
		if exists {
			marketDataLogger.Warnf("Invalid tickType in tick price for reqID %d: %q (error: %v)", reqID, tickTypeStr, err)
		}
		return
	}

	// Handle empty price payload (IBKR sends blank string for stale ticks)
	if priceStr == "" {
		if exists {
			c.subMu.Lock()
			if sub, ok := c.subscriptions[symbol]; ok {
				sub.LastTime = time.Now()
				sub.LastTickAt = sub.LastTime
			}
			c.subMu.Unlock()
		}
		return
	}

	// Parse price with validation
	price, err := strconv.ParseFloat(priceStr, 64)
	if err != nil {
		if exists {
			marketDataLogger.Warnf("Invalid price in tick price for reqID %d: %q (error: %v)", reqID, priceStr, err)
		}
		return
	}

	if !exists {
		// Unknown reqID - might be from previous session or automatic subscription
		// ReqID 6 appears to be an automatic subscription from IBKR for account positions
		if reqID != 6 {
			marketDataLogger.Debugf("Received tick for unknown reqID %d", reqID)
		}
		return
	}

	// Log all market data for debugging with comprehensive tick type mapping
	tickTypeName := "unknown"
	isImportantTick := false
	switch tickType {
	case 1:
		tickTypeName = "bid"
		isImportantTick = true
	case 2:
		tickTypeName = "ask"
		isImportantTick = true
	case 4:
		tickTypeName = "last"
		isImportantTick = true
	case 6:
		tickTypeName = "high"
	case 7:
		tickTypeName = "low"
	case 9:
		tickTypeName = "close"
	case 14:
		tickTypeName = "open"
	case 15:
		tickTypeName = "low_13_weeks"
	case 16:
		tickTypeName = "high_13_weeks"
	case 17:
		tickTypeName = "low_26_weeks"
	case 18:
		tickTypeName = "high_26_weeks"
	case 19:
		tickTypeName = "low_52_weeks"
	case 20:
		tickTypeName = "high_52_weeks"
	case 37:
		tickTypeName = "mark_price"
		isImportantTick = true
	case 66:
		tickTypeName = "delayed_bid"
		isImportantTick = true
	case 67:
		tickTypeName = "delayed_ask"
		isImportantTick = true
	case 68:
		tickTypeName = "delayed_last"
		isImportantTick = true
	case 72:
		tickTypeName = "delayed_high"
	case 73:
		tickTypeName = "delayed_low"
	case 75:
		tickTypeName = "delayed_close"
	case 76:
		tickTypeName = "delayed_open"
	case 221:
		tickTypeName = "mark_price_slow"
	case 225:
		tickTypeName = "auction_data"
		marketDataLogger.Infof("%s AUCTION DATA received (tick 225): %.2f", symbol, price)
	case 232:
		tickTypeName = "last_yield"
	case 233:
		tickTypeName = "rt_volume"
	default:
		tickTypeName = fmt.Sprintf("tick_%d", tickType)
	}

	// If this tick belongs to an option reqID, capture the option quote
	// caches and the option subscription snapshot. Do not fall through to
	// the regular path: gamma fan-outs can touch thousands of option legs,
	// and the regular path logs every important bid/ask tick.
	c.optMu.RLock()
	optSym, isOptionReq := c.optReqIDs[reqID]
	c.optMu.RUnlock()
	if isOptionReq {
		c.subMu.Lock()
		if sub, ok := c.subscriptions[optSym]; ok {
			observedAt := time.Now()
			sub.LastTime = observedAt
			sub.LastTickAt = observedAt
			if price > 0 {
				sub.LastPriceTickAt = observedAt
				stampDisplayPrice(sub, tickType, observedAt)
				sub.Observed = true
				switch tickType {
				case 1, 66:
					sub.Bid = price
				case 2, 67:
					sub.Ask = price
				case 4, 68:
					sub.LastPrice = price
				case 9, 75:
					sub.PrevClose = price
				case 37:
					sub.MarkPrice = price
				}
			}
		}
		c.subMu.Unlock()

		if price > 0 {
			c.optMu.Lock()
			switch tickType {
			case 1, 66:
				c.optQuoteBid[optSym] = price
			case 2, 67:
				c.optQuoteAsk[optSym] = price
			case 9, 75:
				// Per-contract previous close (the option's own prior settle,
				// NOT the underlying's). Used for option-level daily P&L
				// attribution; without this, callers fall back to the
				// underlying's prev close which is meaningless for an option.
				c.optPrevClose[optSym] = price
			}
			c.optMu.Unlock()
		}
		return
	}

	// Log important ticks only if price > 0
	if (isImportantTick || tickType == 225) && price > 0 {
		marketDataLogger.Debugf("%s %s: %.2f", symbol, tickTypeName, price)
	}

	// Update subscription data based on tick type
	c.subMu.Lock()
	defer c.subMu.Unlock()

	sub, exists := c.subscriptions[symbol]
	if !exists || sub.ReqID != reqID {
		return
	}
	// A bond's yield arrives as a price tick; it is never a price.
	if isBondYieldTick(tickType) {
		sub.recordBondYield(tickType, price)
		sub.LastTime = time.Now()
		sub.LastTickAt = sub.LastTime
		return
	}

	// Validate price before updating: reject zero and negative prices to prevent
	// overwriting valid prices with "no quote available" indicators from IBKR.
	// Exception: Very small but positive prices (e.g., 0.0001 for penny stocks) are allowed.
	if price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		// Update LastTime to show we received a tick, but don't update the price
		sub.LastTime = time.Now()
		sub.LastTickAt = sub.LastTime
		return
	}

	// Statistics such as a 52-week high cannot establish a usable quote or
	// finish a live probe. Retain the previous priced observation until then.
	quotePrice := false
	switch tickType {
	case 1, 2, 4, 9, 37, 66, 67, 68, 75:
		quotePrice = true
		sub.Observed = true
		sub.previousQuote = nil
	}
	if tickType >= 66 && tickType <= 76 {
		sub.delayedTicks = true
	}
	if quotePrice && sub.delayedFallback {
		c.recordDelayedQuoteAvailable(symbol)
	}
	if quotePrice && !sub.delayedTicks && c.subscriptionDataType(sub) == 1 {
		sub.fallbackRefusal = nil
		c.absenceMu.Lock()
		delete(c.mktDataAbsent, symbol)
		c.absenceMu.Unlock()
		if sub.liveRetryTimer != nil {
			sub.liveRetryTimer.Stop()
		}
	}

	// Tick types: 1=bid, 2=ask, 4=last, 6=high, 7=low, 9=close, 14=open.
	// Delayed subscriptions use 66/67/68/72/73/75/76 for the same fields.
	// Close (9) is yesterday's regular-session close — the anchor for
	// change-vs-prev-close. IBKR sends it automatically once per reqMktData,
	// regardless of generic-tick flags.
	//
	// Tick types 15-20 (week-range highs/lows) only arrive when the
	// streaming subscribe asked for generic tick 165 (Misc Stats). They are
	// load-bearing for the scan-row 52w column; without them the column
	// would be silently blank for symbols that didn't have an explicit
	// historical-bars fetch.
	switch tickType {
	case 1, 66:
		sub.Bid = price
	case 2, 67:
		sub.Ask = price
	case 4, 68:
		sub.LastPrice = price
	case 6, 72:
		sub.High = price
	case 7, 73:
		sub.Low = price
	case 9, 75:
		sub.PrevClose = price
	case 14, 76:
		sub.Open = price
	case 15:
		sub.Week13Low = price
	case 16:
		sub.Week13High = price
	case 17:
		sub.Week26Low = price
	case 18:
		sub.Week26High = price
	case 19:
		sub.Week52Low = price
	case 20:
		sub.Week52High = price
	case 37:
		// Mark price — see Subscription.MarkPrice. For indices this is
		// often the only price tick the gateway sends.
		sub.MarkPrice = price
	}
	observedAt := time.Now()
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
	if quotePrice {
		sub.LastPriceTickAt = observedAt
	}
	stampDisplayPrice(sub, tickType, observedAt)
}

// handleTickGeneric processes generic tick updates. The wire tick ids
// differ from the generic-tick REQUEST list ids: requesting generic tick
// 106 delivers wire tick 24 (chain-averaged option implied vol of the
// underlying), and requesting generic tick 236 delivers wire tick 46
// (shortable difficulty level) plus wire tick 89 (shortable share count,
// a tickSize — see handleTickSize). An earlier revision matched the
// request ids (106/236) here, which never appear as wire tick types, so
// both surfaces were silently dead: quote IV stayed null and borrow
// inventory reported "unknown" for every symbol (observed 2026-06-11).
// Wire tick 46 is deliberately not handled: its 0–3 difficulty float
// cannot feed the share-count thresholds, and storing it as a share
// count would fire false Borrow-scarce flags.
func (c *Connector) handleTickGeneric(fields []string) {
	// Expected format: [msgID, version, reqID, tickType, value]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	valueStr := fields[4]

	reqID, _ := strconv.Atoi(reqIDStr)
	tickType, _ := strconv.Atoi(tickTypeStr)
	val, _ := strconv.ParseFloat(valueStr, 64)

	// Map reqID to underlying symbol
	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()
	if !exists {
		return
	}

	switch {
	case tickType == 24 && val > 0:
		// 24 = Option Implied Volatility (averaged across the chain — the
		// "IV of the underlying" that retail platforms display), delivered
		// for the generic-tick-106 request.
		iv := val
		if iv > 1.5 { // normalize percent inputs
			iv = iv / 100.0
		}
		c.optMu.Lock()
		c.optIV[symbol] = iv
		// Generic tick 24 is not a per-contract model-computation tick. Clear
		// any prior 13/83 source stamp together with the overwritten value so
		// clock-sensitive callers cannot misclassify it as model IV.
		delete(c.optIVDataType, symbol)
		c.optMu.Unlock()
		// Also write to the per-symbol subscription so MarketDataSnapshot sees
		// it without having to consult the option-IV cache separately.
		c.subMu.Lock()
		if sub, ok := c.subscriptions[symbol]; ok {
			sub.IV = iv
			sub.LastTime = time.Now()
			sub.LastTickAt = sub.LastTime
		}
		c.subMu.Unlock()
	}
}

// handleOptionComputation processes IBKR option computation ticks (msgID 21),
// which provide implied volatility, greeks, and theoretical prices for option
// contracts.
//
// Wire format for IBKR server version ≥ MIN_SERVER_VER_PRICE_BASED_VOLATILITY
// (= 165):
//
//	[msgID, reqID, tickType, tickAttrib, impliedVol, delta, optPrice,
//	 pvDividend, gamma, vega, theta, underlyingPrice]
//
// The connection enforces serverVersion ≥ 124 (`minServerVersionRequired`),
// and current TWS / IB Gateway builds report 200+, so callers always see
// this layout. fields[1]=reqID, fields[2]=tickType, fields[3]=tickAttrib
// (option-computation flags; not consumed yet).
func (c *Connector) handleOptionComputation(fields []string) {
	// New format has 12 fields (legacy had 12 too, but the meaning shifted).
	// The trailing space in IBKR's wire-encoded frame can produce a 13th
	// empty token after Split; accept ≥ 12.
	if len(fields) < 12 {
		return
	}

	reqID, err := strconv.Atoi(fields[1])
	if err != nil {
		return
	}
	tickType, err := strconv.Atoi(fields[2])
	if err != nil {
		return
	}

	parseFloat := func(s string) float64 {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return math.NaN()
		}
		return v
	}

	// fields[3] is tickAttrib (option computation flags); not consumed yet.
	impliedVol := parseFloat(fields[4])
	delta := parseFloat(fields[5])
	optionPrice := parseFloat(fields[6])
	gamma := parseFloat(fields[8])
	vega := parseFloat(fields[9])
	theta := parseFloat(fields[10])
	underlyingPrice := parseFloat(fields[11])

	c.optMu.Lock()
	symbol, exists := c.optReqIDs[reqID]
	if !exists {
		c.optMu.Unlock()
		return
	}

	switch tickType {
	case 10, 80: // live/delayed bid computation
		if optionPrice > 0 {
			c.optQuoteBid[symbol] = optionPrice
		}
	case 11, 81: // live/delayed ask computation
		if optionPrice > 0 {
			c.optQuoteAsk[symbol] = optionPrice
		}
	case 13, 83: // live/delayed model computation — canonical source for greeks
		if impliedVol > 0 {
			if impliedVol > 1.5 {
				impliedVol /= 100.0
			}
			c.optIV[symbol] = impliedVol
			if tickType == 83 {
				c.optIVDataType[symbol] = OptionModelDataTypeDelayed
			} else {
				c.optIVDataType[symbol] = OptionModelDataTypeLive
			}
		}
		// IBKR sends a NaN/sentinel-tagged Greeks row when the model hasn't
		// priced the contract yet (typical for far OTM / illiquid OOH). We
		// only commit Greeks once at least one component is sane — never
		// fabricate zeros where the model abstained.
		g, ok := c.optGreeks[symbol]
		if !ok {
			g = Greeks{}
		}
		seen := c.optGreeksSeen[symbol]
		if saneGreek(delta, 1.05) { // delta bounded by 1; tiny slack for binomial drift
			g.Delta, seen.Delta = delta, true
		}
		if saneGreek(gamma, 10) {
			g.Gamma, seen.Gamma = gamma, true
		}
		if saneGreek(theta, 1e6) {
			g.Theta, seen.Theta = theta, true
		}
		if saneGreek(vega, 1e6) {
			g.Vega, seen.Vega = vega, true
		}
		if g != (Greeks{}) {
			c.optGreeks[symbol] = g
		}
		if seen != (GreekComponents{}) {
			if c.optGreeksSeen == nil {
				c.optGreeksSeen = make(map[string]GreekComponents)
			}
			c.optGreeksSeen[symbol] = seen
		}
		if !math.IsNaN(underlyingPrice) && underlyingPrice > 0 && underlyingPrice < 1e9 {
			c.optUnderlyingPx[symbol] = underlyingPrice
		}
	}

	c.optMu.Unlock()
}

// saneGreek rejects NaN and IBKR's MaxFloat-style sentinel values that fire
// when the gateway emits a Greeks row before the model has priced the
// contract. bound is an asset-class-aware upper magnitude.
func saneGreek(v, bound float64) bool {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	if math.Abs(v) > bound {
		return false
	}
	return true
}

// SubscriptionRejectCh returns the terminal-rejection channel for a tracked
// subscription key. The channel may receive at most one pending rejection and
// is not closed when the subscription ends. It returns nil when the key is not
// tracked or rejection signaling is unavailable; a nil channel can be used
// directly in a select to disable that case.
func (c *Connector) SubscriptionRejectCh(key string) <-chan SubscriptionRejection {
	if key == "" {
		return nil
	}
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub, ok := c.subscriptions[strings.ToUpper(key)]
	if !ok || sub == nil {
		return nil
	}
	return sub.RejectCh
}

// pushSubscriptionRejection signals fast-abort to any in-flight poller
// watching this reqID's subscription. Non-blocking: the channel is
// buffered 1 and we drop on a full buffer so the error-handler goroutine
// never stalls. The drop is benign — the consumer's first read already
// carries the abort signal, and the specific code/message of subsequent
// rejections does not matter to the poller (every terminal code means
// "this subscription will never produce ticks").
//
// Looked up via reqIDMap (the same lookup handleIBKRError already does
// for recovery routing). Subscriptions created without a channel (test
// fixtures, scaffolding) silently no-op.
func (c *Connector) pushSubscriptionRejection(reqID, code int, message string) {
	if reqID <= 0 || !isTerminalSubscriptionError(code) {
		return
	}
	c.subMu.RLock()
	var ch chan SubscriptionRejection
	if sym, ok := c.reqIDMap[reqID]; ok {
		if sub, ok := c.subscriptions[sym]; ok && sub != nil {
			ch = sub.RejectCh
		}
	}
	c.subMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- SubscriptionRejection{Code: code, Message: message}:
	default:
	}
}

func (c *Connector) handleIBKRErrorFrom(origin ConnectorSessionBinding, fields []string) (postBarrier func()) {
	if len(fields) < 4 {
		return
	}
	// Parse reqID and code
	reqID := 0
	if len(fields) > 2 {
		if v, err := strconv.Atoi(fields[2]); err == nil {
			reqID = v
		}
	}
	code := 0
	if len(fields) > 3 {
		if v, err := strconv.Atoi(fields[3]); err == nil {
			code = v
		}
	}
	rawMsg := ""
	if len(fields) > 4 {
		rawMsg = fields[4]
	}
	// The reader holds the publication read side (rlockPublication).
	c.evidenceBarrier.RLock()
	defer c.evidenceBarrier.RUnlock()
	if !c.SessionReceiptCurrent(origin) {
		c.notifyOrderErrorLifecycleUnderBarrier(origin, reqID, code, rawMsg, "")
		return
	}
	if reqID > 0 && c.failPendingExactHistoricalRoute(reqID, code, rawMsg) {
		c.recordDataFarmNotice(code, rawMsg, time.Now())
		return
	}

	// Fast-abort signal for in-flight pollers. Sent first so a code-200
	// rejection on a per-leg market-data subscription unblocks the
	// consumer before any of the recovery branches below (some of which
	// take subMu in write mode or kick off background refreshes). The
	// Connection layer has already released this reqID's market-data
	// slot in handleErrorMessage; the signal here is the consumer-side
	// counterpart.
	rejectionMsg := ""
	if len(fields) > 4 {
		rejectionMsg = fields[4]
	}
	c.pushSubscriptionRejection(reqID, code, rejectionMsg)

	// Map to symbol if available (subscriptions or historical request)
	symbol := ""
	histPending := false
	histOwnsNoticeCollision := false
	if reqID > 0 {
		c.subMu.RLock()
		symbol = c.reqIDMap[reqID]
		c.subMu.RUnlock()
		if symbol == "" {
			c.historicalMu.Lock()
			if hr, ok := c.historicalReqs[reqID]; ok {
				symbol = hr.symbol
				histPending = true
				histOwnsNoticeCollision = hr.requestOwnsNoticeCollision
			}
			c.historicalMu.Unlock()
		}
		if symbol == "" {
			if alias, ok := c.conn.lookupReqAlias(reqID); ok && alias.symbol != "" {
				symbol = alias.symbol
			}
		}
	}

	// The legacy msgErrMsg path shares the same multiplexed order/request-id
	// collision as msg-204. A FEE_RATE request explicitly owns this closed set
	// of request codes, so do not fabricate an order error when the integers
	// overlap. Explicit order codes remain order-owned.
	if !(histPending && histOwnsNoticeCollision && historicalNoticeOwnsIDCollision(code)) {
		c.notifyOrderErrorLifecycleUnderBarrier(origin, reqID, code, rawMsg, "")
	}
	c.recordDataFarmNotice(code, rawMsg, time.Now())
	upperMsg := strings.ToUpper(rawMsg)
	upperSymbol := strings.ToUpper(symbol)
	if symbol != "" && symbol != upperSymbol {
		symbol = upperSymbol
	}
	parserMisalign := noticeSignalsParserMisalignment(code, rawMsg)
	if parserMisalign {
		context := c.parserContext(symbol)
		if context != "" {
			ibkrLogger.Errorf("[IBKR] Parser misalignment detected (code=%d reqID=%d symbol=%s): %s | frame=%s", code, reqID, symbol, rawMsg, context)
		} else {
			ibkrLogger.Errorf("[IBKR] Parser misalignment detected (code=%d reqID=%d symbol=%s): %s", code, reqID, symbol, rawMsg)
		}
	}

	// If this error targets an outstanding historical request, fail it immediately
	if histPending {
		if code == 0 || code == -1 || (code >= 2100 && code < 2200) {
			return // informational notices
		}
		msg := rawMsg
		hErr := &HistoricalRequestError{Code: code, Message: msg}
		switch code {
		case 162:
			if hErr.Message == "" {
				hErr.Message = "historical data pacing violation"
			}
			hErr.RetryAfter = c.nextHistoricalBackoff(symbol)
		case 321:
			if hErr.Message == "" {
				hErr.Message = "historical data request failed validation"
			}
			c.resetHistoricalBackoff(symbol)
		default:
			c.resetHistoricalBackoff(symbol)
		}
		c.failHistoricalRequest(reqID, hErr)
		if symbol != "" {
			if code == 366 || (code == 162 && strings.Contains(upperMsg, "NO DATA")) {
				_, postBarrier = c.registerInactiveCandidatePostAction(symbol, rawMsg)
			}
		}
		return
	}

	if code == 200 && symbol != "" {
		if strings.Contains(upperMsg, "NO SECURITY DEFINITION HAS BEEN FOUND") {
			marked, post := c.registerInactiveCandidatePostAction(symbol, rawMsg)
			postBarrier = joinPostActions(postBarrier, post)
			if marked {
				return
			}
		}
	}

	switch code {
	case 2108: // Market data farm disconnected
		// Mark subs unobserved to force refresh path
		c.subMu.Lock()
		for _, sub := range c.subscriptions {
			sub.Observed = false
		}
		c.subMu.Unlock()
	case 2119, 2104, 200, 320, 321, 354:
		// Never launch an unbound recovery request from an inbound socket
		// callback. Ordinary pollers own resubscription after current-session
		// state has settled; a retired reader therefore cannot write on its
		// successor socket.
	}
	return postBarrier
}

func (c *Connector) parserContext(symbol string) string {
	conn := c.conn
	if conn == nil {
		return ""
	}
	return conn.parserContext(symbol)
}

func (c *Connector) handleHistoricalData(fields []string) {
	if len(fields) < 2 {
		return
	}

	// For serverVersion >= 124, no version field in historical data messages
	// (We require minimum serverVersion 124, so version field never present)
	idx := 1

	if idx >= len(fields) {
		return
	}

	reqID, err := strconv.Atoi(fields[idx])
	if err != nil {
		return
	}
	idx++

	req := c.getHistoricalRequest(reqID)
	if req == nil {
		return
	}
	if req.requireEpoch && !c.HistoricalSessionCurrent(HistoricalSessionBinding{connector: c, connection: req.connection, epoch: req.epoch}) {
		c.failHistoricalRequest(reqID, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable})
		return
	}

	serverVersion := 0
	if c.conn != nil {
		serverVersion = c.conn.ServerVersion()
	}
	legacyFormat := false
	if serverVersion > 0 {
		legacyFormat = serverVersion < minServerVerHistoricalDataEnd
	} else if idx < len(fields) {
		// Auto-detect: if next field is non-numeric treat as legacy header
		if _, err := strconv.Atoi(fields[idx]); err != nil {
			legacyFormat = true
		}
	}

	start := ""
	end := ""
	if legacyFormat {
		start = safeField(fields, &idx)
		end = safeField(fields, &idx)
	}

	count := 0
	var countErr error
	if idx < len(fields) {
		if v, err := strconv.Atoi(fields[idx]); err == nil {
			count = v
		} else {
			countErr = err
		}
		idx++
	}
	if req.strictDaily && (countErr != nil || count < 0) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "invalid_bar_count"})
		return
	}
	if req.maxBars > 0 && count > req.maxBars {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "series_size_limit"})
		return
	}
	bars, parseErr := parseHistoricalBars(fields, &idx, count, req.strictDaily)
	if parseErr != nil {
		c.failHistoricalRequest(reqID, parseErr)
		return
	}
	if req.strictDaily && !historicalPayloadConsumed(fields, idx) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "trailing_payload"})
		return
	}

	result := historicalResult{
		start: start,
		end:   end,
		bars:  bars,
	}
	if req.waitForEnd && !legacyFormat {
		if err := c.bufferHistoricalResult(reqID, result); err != nil {
			c.failHistoricalRequest(reqID, err)
		}
		return
	}
	c.completeHistoricalRequest(reqID, result)
}

// The wire decoder retains one final empty field for the protocol NUL delimiter.
// Accept that delimiter only; additional empty or nonempty fields are corruption.
func historicalPayloadConsumed(fields []string, idx int) bool {
	return idx == len(fields) || (idx == len(fields)-1 && fields[idx] == "")
}

func parseHistoricalBars(fields []string, idx *int, count int, strictDaily bool) ([]HistoricalBar, error) {
	// Each bar needs eight fields. Validate before trusting a wire count as an
	// allocation size, including for legacy non-strict callers.
	if count < 0 {
		return nil, &HistoricalDataValidationError{Reason: "invalid_bar_count"}
	}
	if *idx < 0 || *idx > len(fields) || count > (len(fields)-*idx)/8 {
		return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
	}
	bars := make([]HistoricalBar, 0, count)
	for range count {
		if *idx >= len(fields) {
			if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
			}
			break
		}

		dateStr := fields[*idx]
		*idx++
		// Require six scalar fields (open, high, low, close, volume, average)
		// plus barCount.
		if *idx+6 >= len(fields) {
			if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "truncated_bar"}
			}
			break
		}

		values := [6]float64{}
		for i := range values {
			if strictDaily {
				value, err := strconv.ParseFloat(strings.TrimSpace(fields[*idx]), 64)
				if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
					return nil, &HistoricalDataValidationError{Reason: "invalid_numeric"}
				}
				if i < 4 && value < 0 {
					return nil, &HistoricalDataValidationError{Reason: "invalid_ohlc"}
				}
				values[i] = value
			} else {
				values[i] = parseFloat(fields[*idx])
			}
			*idx++
		}
		openVal, highVal, lowVal, closeVal := values[0], values[1], values[2], values[3]
		if strictDaily && (highVal < lowVal || highVal < openVal || highVal < closeVal || lowVal > openVal || lowVal > closeVal) {
			return nil, &HistoricalDataValidationError{Reason: "incoherent_ohlc"}
		}

		barCount := 0
		if *idx < len(fields) {
			if value, err := strconv.Atoi(fields[*idx]); err == nil {
				barCount = value
			} else if strictDaily {
				return nil, &HistoricalDataValidationError{Reason: "invalid_bar_count"}
			}
			*idx++
		}

		barTime, timeErr := parseHistoricalTimestamp(dateStr)
		if strictDaily && timeErr != nil {
			return nil, &HistoricalDataValidationError{Reason: "invalid_daily_as_of"}
		}
		bars = append(bars, HistoricalBar{
			Time:     barTime,
			Date:     dateStr,
			Open:     openVal,
			High:     highVal,
			Low:      lowVal,
			Close:    closeVal,
			Volume:   int64(values[4]),
			Average:  values[5],
			BarCount: barCount,
		})
	}
	return bars, nil
}

func (c *Connector) handleHistoricalDataEnd(fields []string) {
	// Accept modern unversioned and legacy versioned end receipts. The wire
	// decoder retains the final delimiter; it is not an additional data field.
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	idx := 1
	switch len(fields) {
	case 4: // message, request, start, end
	case 5: // message, version, request, start, end
		if fields[1] != "6" {
			return
		}
		idx = 2
	default:
		return
	}

	reqID, err := strconv.Atoi(fields[idx])
	if err != nil {
		return
	}
	idx++
	if req := c.getHistoricalRequest(reqID); req != nil && req.requireEpoch &&
		!c.HistoricalSessionCurrent(HistoricalSessionBinding{connector: c, connection: req.connection, epoch: req.epoch}) {
		c.failHistoricalRequest(reqID, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable})
		return
	}

	start := ""
	if idx < len(fields) {
		start = fields[idx]
		idx++
	}
	end := ""
	if idx < len(fields) {
		end = fields[idx]
		idx++
	}
	if req := c.getHistoricalRequest(reqID); req != nil && req.strictDaily && !historicalPayloadConsumed(fields, idx) {
		c.failHistoricalRequest(reqID, &HistoricalDataValidationError{Reason: "trailing_payload"})
		return
	}

	c.historicalMu.Lock()
	req := c.historicalReqs[reqID]
	result := historicalResult{start: start, end: end}
	if req != nil {
		result.bars = slices.Clone(req.bufferedBars)
		result.err = req.bufferedErr
	}
	c.historicalMu.Unlock()
	c.completeHistoricalRequest(reqID, result)
}

func safeField(fields []string, idx *int) string {
	if *idx >= len(fields) {
		return ""
	}
	val := fields[*idx]
	*idx = *idx + 1
	return val
}

func parseFloat(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseHistoricalTimestamp(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty historical timestamp")
	}

	normalized := strings.ReplaceAll(raw, "  ", " ")

	layouts := []string{
		"20060102 15:04:05",
		"20060102",
	}

	for _, layout := range layouts {
		if ts, err := time.ParseInLocation(layout, normalized, time.UTC); err == nil {
			return ts, nil
		}
	}
	if epoch, err := strconv.ParseInt(normalized, 10, 64); err == nil && epoch > 0 {
		return time.Unix(epoch, 0).UTC(), nil
	}

	return time.Time{}, fmt.Errorf("unable to parse historical timestamp: %s", raw)
}

func (c *Connector) getHistoricalRequest(reqID int) *historicalRequest {
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	return c.historicalReqs[reqID]
}

type historicalRequestOptions struct {
	endDateTime                string
	maxBars                    int
	chartBarSize               string
	chartOutsideRTH            bool
	strictDaily                bool
	waitForEnd                 bool
	requestOwnsNoticeCollision bool
	formatDate                 int
	session                    HistoricalSessionBinding
	requireEpoch               bool
}

func (c *Connector) createHistoricalRequestWithOptions(reqID int, symbol string, options historicalRequestOptions) *historicalRequest {
	req := &historicalRequest{
		sentAt:   time.Now(),
		intraday: options.chartBarSize != "" && options.chartBarSize != "1 day", symbol: symbol,
		result:                     make(chan historicalResult, 1),
		strictDaily:                options.strictDaily,
		maxBars:                    options.maxBars,
		waitForEnd:                 options.waitForEnd,
		requestOwnsNoticeCollision: options.requestOwnsNoticeCollision,
		connection:                 options.session.connection,
		epoch:                      options.session.epoch,
		requireEpoch:               options.requireEpoch,
	}
	c.historicalMu.Lock()
	c.historicalReqs[reqID] = req
	c.historicalMu.Unlock()
	return req
}

func (c *Connector) bufferHistoricalResult(reqID int, res historicalResult) error {
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	req := c.historicalReqs[reqID]
	if req == nil {
		return nil
	}
	if req.maxBars > 0 && len(res.bars) > req.maxBars-len(req.bufferedBars) {
		return &HistoricalDataValidationError{Reason: "series_size_limit"}
	}
	if req.strictDaily {
		barKey := func(bar HistoricalBar) string {
			if req.intraday {
				return bar.Time.UTC().Format(time.RFC3339Nano)
			}
			return bar.Time.UTC().Format("2006-01-02")
		}
		seen := make(map[string]struct{}, len(req.bufferedBars)+len(res.bars))
		for _, bar := range req.bufferedBars {
			seen[barKey(bar)] = struct{}{}
		}
		for _, bar := range res.bars {
			date := barKey(bar)
			if _, duplicate := seen[date]; duplicate {
				return &HistoricalDataValidationError{Reason: "duplicate_session_date"}
			}
			seen[date] = struct{}{}
		}
	}
	req.bufferedBars = append(req.bufferedBars, res.bars...)
	if res.err != nil {
		req.bufferedErr = res.err
	}
	return nil
}

func (c *Connector) completeHistoricalRequest(reqID int, res historicalResult) {
	c.historicalMu.Lock()
	req, ok := c.historicalReqs[reqID]
	if ok {
		delete(c.historicalReqs, reqID)
	}
	c.historicalMu.Unlock()
	if !ok {
		return
	}
	req.result <- res
	close(req.result)
	if len(res.bars) > 0 {
		c.resetHistoricalBackoff(req.symbol)
	}
}

func (c *Connector) failHistoricalRequest(reqID int, err error) {
	c.completeHistoricalRequest(reqID, historicalResult{err: err})
}

// errHistorySessionEnded fails a history read whose broker session ended
// before the answer (see endSessionHistory).
var errHistorySessionEnded = fmt.Errorf("%w: the broker session ended before the history answer", ErrIBKRUnavailable)

// endSessionHistory fails every history read still waiting on conn, whose
// session has ended. TWS answers a request only on the session that carried
// it, so each read would otherwise wait out its own budget for an answer that
// cannot come: two minutes for a breadth read, which held the breadth refresh
// open until 23:47:00 after TWS's 23:45 restart (2026-10-01, 10-02, 10-06 and
// 10-07). The failure is neither an answer nor a timeout to the answer-path
// accounting. A read bound to another Connection is left alone.
func (c *Connector) endSessionHistory(conn *Connection) {
	c.mu.RLock()
	owned := c.conn == conn
	c.mu.RUnlock()
	if !owned {
		return
	}
	c.historicalMu.Lock()
	ended := make([]int, 0, len(c.historicalReqs))
	for reqID, req := range c.historicalReqs {
		if req.connection == nil || req.connection == conn {
			ended = append(ended, reqID)
		}
	}
	c.historicalMu.Unlock()
	for _, reqID := range ended {
		c.failHistoricalRequest(reqID, errHistorySessionEnded)
	}
}

func (c *Connector) nextHistoricalBackoff(symbol string) time.Duration {
	const base = 30 * time.Second
	const maxDelay = 5 * time.Minute

	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()

	count := min(c.historicalBackoff[symbol]+1, 10)
	c.historicalBackoff[symbol] = count

	delay := min(base*time.Duration(1<<(count-1)), maxDelay)
	return delay
}

func (c *Connector) resetHistoricalBackoff(symbol string) {
	c.historicalMu.Lock()
	delete(c.historicalBackoff, symbol)
	c.historicalMu.Unlock()
}

func formatHistoricalDuration(lookbackDays int) string {
	if lookbackDays <= 0 {
		return "1 D"
	}
	if lookbackDays <= 365 {
		return fmt.Sprintf("%d D", lookbackDays)
	}
	years := (lookbackDays + 364) / 365
	if years == 1 {
		return "1 Y"
	}
	return fmt.Sprintf("%d Y", years)
}

// FetchHistoricalDailyBars requests daily bars; cancellation best-effort cancels the wire request.
func (c *Connector) FetchHistoricalDailyBars(ctx context.Context, symbol string, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	return c.fetchHistoricalDailyBars(ctx, symbol, lookbackDays, timeout, "")
}

// FetchHistoricalDailyBarsWhatToShow requests daily bars using the normalized
// whatToShow value supplied by the caller, without feed fallback.
func (c *Connector) FetchHistoricalDailyBarsWhatToShow(ctx context.Context, symbol string, lookbackDays int, whatToShow string, timeout time.Duration) ([]HistoricalBar, error) {
	cleanWhat, err := normalizeHistoricalWhatToShow(whatToShow)
	if err != nil {
		return nil, err
	}
	return c.fetchHistoricalDailyBars(ctx, symbol, lookbackDays, timeout, cleanWhat)
}

func (c *Connector) fetchHistoricalDailyBars(ctx context.Context, symbol string, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.IsReady() {
		return nil, fmt.Errorf("IBKR connection not ready")
	}

	symbol = strings.ToUpper(symbol)
	if _, inactive := c.inactiveReason(symbol); inactive {
		return nil, ErrSymbolInactive
	}

	if lookbackDays <= 0 {
		lookbackDays = 400
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}

	secType, exchange, currency, primary := classifySymbol(symbol)
	// Dual-class shares use IBKR's space form to avoid code-200 rejection.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}
	baseContract := Contract{
		Symbol:      wireSymbol,
		SecType:     secType,
		Exchange:    exchange,
		PrimaryExch: primary,
		Currency:    currency,
	}

	return c.fetchHistoricalDailyBarsWithBase(ctx, symbol, baseContract, primary, lookbackDays, timeout, true, forceWhatToShow)
}

// FetchHistoricalDailyBarsWithContract requests daily bars using the supplied route.
func (c *Connector) FetchHistoricalDailyBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	return c.fetchHistoricalDailyBarsWithContract(ctx, contract, lookbackDays, timeout, "")
}

// FetchHistoricalDailyTradeBarsWithContract requests only TRADES daily bars
// using the supplied exact route. Unlike the general history helper, it never
// falls back to midpoint or adjusted-last data.
func (c *Connector) FetchHistoricalDailyTradeBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	if contract.ConID == 0 {
		return nil, fmt.Errorf("exact contract ID is required for TRADES history")
	}
	return c.fetchHistoricalDailyBarsWithContract(ctx, contract, lookbackDays, timeout, "TRADES")
}

// FetchHistoricalDailyFeeRates requests daily stock-borrow fee-rate bars for
// an exact broker contract. It pins FEE_RATE and requires a positive ConID; a
// missing route may be completed only by exact-ConID contract details. Identical
// concurrent requests share one result through IBKR's cooldown window.
func (c *Connector) FetchHistoricalDailyFeeRates(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	contract = normalizeExactHistoricalContract(contract)
	if contract.ConID <= 0 {
		return nil, &HistoricalDataValidationError{Reason: "missing_contract_id"}
	}
	if contract.Symbol == "" {
		return nil, &HistoricalDataValidationError{Reason: "missing_symbol"}
	}
	if contract.SecType != "STK" {
		return nil, &HistoricalDataValidationError{Reason: "unsupported_security_type"}
	}
	if contract.Currency == "" {
		return nil, &HistoricalDataValidationError{Reason: "incomplete_exact_route"}
	}
	if !HistoricalFeeRateUSRouteSupported(contract, contract.Exchange != "") {
		return nil, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	if lookbackDays <= 0 {
		lookbackDays = 7
	}
	if timeout <= 0 {
		timeout = historicalFeeRateBackendTimeout
	}
	binding, ok := c.CaptureHistoricalSession()
	if !ok {
		return nil, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}

	key := "fee-rate\x00" + historicalDailyFeeRateKey(contract, lookbackDays)
	flight, leader := c.acquireHistoricalExactFlight(key, binding)
	if leader {
		go c.runHistoricalDailyFeeRateFlight(flight, binding, contract, lookbackDays)
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-flight.done:
		return slices.Clone(flight.bars), cloneSanitizedHistoricalError(flight.err)
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
}

// ResolveExactHistoricalStockRoute completes a missing executable exchange
// only through an exact positive-ConID contract-details request. It rejects
// wrong, missing, or ambiguous details and never substitutes symbol identity.
func (c *Connector) ResolveExactHistoricalStockRoute(ctx context.Context, contract Contract, timeout time.Duration) (Contract, error) {
	return c.resolveExactHistoricalStockRoute(ctx, contract, timeout)
}

func normalizeExactHistoricalContract(contract Contract) Contract {
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	contract.Exchange = strings.ToUpper(strings.TrimSpace(contract.Exchange))
	contract.PrimaryExch = strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	contract.LocalSymbol = strings.TrimSpace(contract.LocalSymbol)
	contract.TradingClass = strings.TrimSpace(contract.TradingClass)
	contract.SecIDType = strings.TrimSpace(contract.SecIDType)
	contract.SecID = strings.TrimSpace(contract.SecID)
	return contract
}

var historicalFeeRateUSExchanges = map[string]struct{}{
	"AMEX": {}, "ARCA": {}, "NASDAQ": {}, "NYSE": {}, "SMART": {},
}

// HistoricalFeeRateUSRouteSupported restricts FEE_RATE to the embedded U.S.
// cash-equity calendar and a closed set of exact IBKR stock routes.
func HistoricalFeeRateUSRouteSupported(contract Contract, requireExchange bool) bool {
	contract = normalizeExactHistoricalContract(contract)
	if contract.SecType != "STK" || contract.Currency != "USD" {
		return false
	}
	if contract.PrimaryExch != "" {
		if _, ok := historicalFeeRateUSExchanges[contract.PrimaryExch]; !ok {
			return false
		}
	}
	if contract.Exchange == "" {
		return !requireExchange && contract.PrimaryExch != ""
	}
	_, ok := historicalFeeRateUSExchanges[contract.Exchange]
	return ok
}

// sendExactHistoricalStockRouteRequest is the positive-ConID contract-details
// encoder used only by the FEE_RATE fallback. It checks the socket epoch before
// writer access so reconnect cannot redirect the request.
func (c *Connection) sendExactHistoricalStockRouteRequest(ctx context.Context, contract Contract, reqID int, epoch uint64) error {
	c.registerReqAlias(ctx, reqID, contract)
	fields := []any{
		reqContractData,
		8,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		"",
		contract.Right,
		"",
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		0,
		contract.SecIDType,
		contract.SecID,
		"",
	}
	return c.sendMessageWithTypeContextForEpoch(ctx, c.encodeMsg(fields...), RequestTypeGeneral, epoch, true)
}

// requestHistoricalDailyFeeRateForEpoch is the closed, epoch-bound FEE_RATE encoder.
func (c *Connection) requestHistoricalDailyFeeRateForEpoch(
	ctx context.Context,
	contract Contract,
	lookbackDays int,
	epoch uint64,
	beforeSend func(int),
) (int, error) {
	if !c.IsConnected() || c.BrokerSessionEpoch() != epoch {
		return 0, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err := c.requireServerVersion("RequestHistoricalData"); err != nil {
		return 0, err
	}
	if contract.ConID <= 0 || !HistoricalFeeRateUSRouteSupported(contract, true) {
		return 0, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	reqID, err := c.reserveRequestID(nil)
	if err != nil {
		return 0, err
	}
	multiplier := ""
	if contract.Multiplier != 0 {
		multiplier = strconv.Itoa(contract.Multiplier)
	}
	fields := []any{
		reqHistoricalData,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		"",
		contract.Right,
		multiplier,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		false,
	}
	if contract.SecIDType != "" || contract.SecID != "" {
		fields = append(fields, contract.SecIDType, contract.SecID)
	}
	fields = append(fields,
		"",
		"1 day",
		formatHistoricalDuration(lookbackDays),
		true,
		"FEE_RATE",
		2,
		false,
		"",
	)
	if beforeSend != nil {
		beforeSend(reqID)
	}
	if err := c.sendMessageWithTypeContextForEpoch(ctx, c.encodeMsg(fields...), RequestTypeHistorical, epoch, true); err != nil {
		return 0, fmt.Errorf("failed to request historical FEE_RATE data: %w", err)
	}
	return reqID, nil
}

func (c *Connection) cancelHistoricalDataForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	if reqID <= 0 {
		return nil
	}
	msg := c.encodeMsg(cancelHistoricalData, 1, reqID)
	return c.sendMessageWithTypeContextForEpoch(ctx, msg, RequestTypeHistorical, epoch, true)
}

func historicalDailyFeeRateKey(contract Contract, lookbackDays int) string {
	return strings.Join([]string{
		strconv.Itoa(contract.ConID),
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strconv.FormatFloat(contract.Strike, 'g', -1, 64),
		contract.Right,
		strconv.Itoa(contract.Multiplier),
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		contract.SecIDType,
		contract.SecID,
		formatHistoricalDuration(lookbackDays),
		"1 day",
		"FEE_RATE",
		"useRTH=1",
		"formatDate=2",
	}, "\x00")
}

func (c *Connector) historicalClock() time.Time {
	if c.historicalNow != nil {
		return c.historicalNow()
	}
	return time.Now()
}

func (c *Connector) acquireHistoricalExactFlight(key string, binding HistoricalSessionBinding) (*historicalExactFlight, bool) {
	now := c.historicalClock()
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	for candidateKey, candidate := range c.historicalExactFlights {
		if !candidate.expiresAt.IsZero() && !now.Before(candidate.expiresAt) {
			delete(c.historicalExactFlights, candidateKey)
		}
	}
	if flight := c.historicalExactFlights[key]; flight != nil {
		if flight.connection == binding.connection && flight.epoch == binding.epoch {
			return flight, false
		}
		delete(c.historicalExactFlights, key)
	}
	flight := &historicalExactFlight{done: make(chan struct{}), connection: binding.connection, epoch: binding.epoch}
	c.historicalExactFlights[key] = flight
	return flight, true
}

func (c *Connector) runHistoricalDailyFeeRateFlight(flight *historicalExactFlight, binding HistoricalSessionBinding, contract Contract, lookbackDays int) {
	flightCtx, cancel := context.WithTimeout(context.Background(), historicalFeeRateBackendTimeout)
	defer cancel()
	var err error
	if contract.Exchange == "" {
		contract, err = c.resolveExactHistoricalStockRoute(flightCtx, contract, historicalExactRouteBackendTimeout)
	}
	var bars []HistoricalBar
	if err == nil && c.HistoricalSessionCurrent(binding) {
		bars, err = c.fetchHistoricalWithContractOptions(
			flightCtx,
			contract.Symbol,
			contract,
			lookbackDays,
			historicalFeeRateBackendTimeout,
			"FEE_RATE",
			historicalRequestOptions{
				strictDaily: true, waitForEnd: true, requestOwnsNoticeCollision: true, formatDate: 2,
				session: binding, requireEpoch: true,
			},
		)
	} else if err == nil {
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err == nil && len(bars) == 0 {
		err = &HistoricalRequestError{Category: HistoricalFailureNoData}
	}
	if err == nil && !c.HistoricalSessionCurrent(binding) {
		bars = nil
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err != nil {
		bars = nil
		err = sanitizeExactHistoricalError(err)
	}

	c.historicalMu.Lock()
	flight.bars = slices.Clone(bars)
	flight.err = err
	flight.completedAt = c.historicalClock()
	flight.expiresAt = flight.completedAt.Add(historicalIdenticalRequestCooldown)
	close(flight.done)
	c.historicalMu.Unlock()
}

func (c *Connector) resolveExactHistoricalStockRoute(ctx context.Context, contract Contract, timeout time.Duration) (Contract, error) {
	contract = normalizeExactHistoricalContract(contract)
	if contract.ConID <= 0 || contract.Symbol == "" || contract.SecType != "STK" || contract.Currency == "" {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
	}
	if !HistoricalFeeRateUSRouteSupported(contract, contract.Exchange != "") {
		return Contract{}, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	if contract.Exchange != "" {
		return contract, nil
	}
	if timeout <= 0 {
		timeout = historicalExactRouteBackendTimeout
	}
	binding, ok := c.CaptureHistoricalSession()
	if !ok {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	key := "fee-route\x00" + historicalDailyFeeRateKey(contract, 0)
	flight, leader := c.acquireHistoricalExactFlight(key, binding)
	if leader {
		go c.runExactHistoricalStockRouteFlight(flight, binding, contract)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case <-flight.done:
		return flight.route, cloneSanitizedHistoricalError(flight.err)
	case <-waitCtx.Done():
		return Contract{}, waitCtx.Err()
	}
}

func (c *Connector) runExactHistoricalStockRouteFlight(flight *historicalExactFlight, binding HistoricalSessionBinding, contract Contract) {
	ctx, cancel := context.WithTimeout(context.Background(), historicalExactRouteBackendTimeout)
	defer cancel()
	route, err := c.resolveExactHistoricalStockRouteWire(ctx, binding, contract)
	if err == nil && !c.HistoricalSessionCurrent(binding) {
		route = Contract{}
		err = &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err != nil {
		route = Contract{}
		err = sanitizeExactHistoricalError(err)
	}
	now := c.historicalClock()
	expiresAt := now.Add(historicalIdenticalRequestCooldown)
	if err == nil {
		expiresAt = now.Add(historicalExactRouteSuccessTTL)
	}
	c.historicalMu.Lock()
	flight.route = route
	flight.err = err
	flight.completedAt = now
	flight.expiresAt = expiresAt
	close(flight.done)
	c.historicalMu.Unlock()
}

func (c *Connector) resolveExactHistoricalStockRouteWire(ctx context.Context, binding HistoricalSessionBinding, contract Contract) (Contract, error) {
	if !c.HistoricalSessionCurrent(binding) {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	conn := binding.connection

	reqID, err := conn.reserveRequestID(nil)
	if err != nil {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	detailsCh := make(chan ContractDetailsLite, 8)
	doneCh := make(chan struct{}, 1)
	failureCh := make(chan error, 1)
	overflowCh := make(chan struct{}, 1)
	serverVersion := conn.serverVersion
	dataHandlerID := conn.RegisterHandler(msgContractData, func(fields []string) {
		if conn.BrokerSessionEpoch() != binding.epoch {
			return
		}
		if detail, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *detail:
			default:
				select {
				case overflowCh <- struct{}{}:
				default:
				}
			}
		}
	})
	endHandlerID := conn.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if conn.BrokerSessionEpoch() != binding.epoch {
			return
		}
		if len(fields) < 3 {
			return
		}
		id, _ := strconv.Atoi(fields[2])
		if id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})
	c.historicalMu.Lock()
	c.historicalRouteReqs[reqID] = failureCh
	c.historicalMu.Unlock()
	defer func() {
		conn.UnregisterHandler(msgContractData, dataHandlerID)
		conn.UnregisterHandler(msgContractDataEnd, endHandlerID)
		c.historicalMu.Lock()
		delete(c.historicalRouteReqs, reqID)
		c.historicalMu.Unlock()
	}()

	if !c.HistoricalSessionCurrent(binding) {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err := conn.sendExactHistoricalStockRouteRequest(ctx, contract, reqID, binding.epoch); err != nil {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	details := make([]ContractDetailsLite, 0, 1)
	for {
		select {
		case detail := <-detailsCh:
			details = append(details, detail)
		case <-overflowCh:
			return Contract{}, &HistoricalDataValidationError{Reason: "contract_details_overflow"}
		case <-doneCh:
			for {
				select {
				case detail := <-detailsCh:
					details = append(details, detail)
				case <-overflowCh:
					return Contract{}, &HistoricalDataValidationError{Reason: "contract_details_overflow"}
				default:
					return exactHistoricalStockRoute(contract, details)
				}
			}
		case routeErr := <-failureCh:
			return Contract{}, routeErr
		case <-ctx.Done():
			return Contract{}, ctx.Err()
		}
	}
}

func exactHistoricalStockRoute(contract Contract, details []ContractDetailsLite) (Contract, error) {
	var selected ContractDetailsLite
	for _, detail := range details {
		detail.Symbol = strings.ToUpper(strings.TrimSpace(detail.Symbol))
		detail.SecType = strings.ToUpper(strings.TrimSpace(detail.SecType))
		detail.Exchange = strings.ToUpper(strings.TrimSpace(detail.Exchange))
		detail.PrimaryExch = strings.ToUpper(strings.TrimSpace(detail.PrimaryExch))
		detail.Currency = strings.ToUpper(strings.TrimSpace(detail.Currency))
		detail.LocalSymbol = strings.TrimSpace(detail.LocalSymbol)
		detail.TradingClass = strings.TrimSpace(detail.TradingClass)
		if detail.ConID != contract.ConID || detail.Symbol != contract.Symbol || detail.SecType != contract.SecType ||
			detail.Currency != contract.Currency || detail.Exchange == "" ||
			(contract.PrimaryExch != "" && detail.PrimaryExch != "" && detail.PrimaryExch != contract.PrimaryExch) ||
			(contract.LocalSymbol != "" && detail.LocalSymbol != "" && detail.LocalSymbol != contract.LocalSymbol) ||
			(contract.TradingClass != "" && detail.TradingClass != "" && detail.TradingClass != contract.TradingClass) {
			return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
		}
		if selected.ConID != 0 && (detail.Exchange != selected.Exchange || detail.PrimaryExch != selected.PrimaryExch ||
			detail.LocalSymbol != selected.LocalSymbol || detail.TradingClass != selected.TradingClass) {
			return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
		}
		selected = detail
	}
	if selected.ConID == 0 {
		return Contract{}, &HistoricalRequestError{Category: HistoricalFailureContractUnavailable}
	}
	resolved := contract
	resolved.Exchange = selected.Exchange
	if selected.PrimaryExch != "" {
		resolved.PrimaryExch = selected.PrimaryExch
	}
	if resolved.LocalSymbol == "" {
		resolved.LocalSymbol = selected.LocalSymbol
	}
	if resolved.TradingClass == "" {
		resolved.TradingClass = selected.TradingClass
	}
	if !HistoricalFeeRateUSRouteSupported(resolved, true) {
		return Contract{}, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	return resolved, nil
}

func sanitizeExactHistoricalError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*HistoricalDataValidationError](err); ok {
		return &HistoricalRequestError{Category: HistoricalFailureInvalidPayload}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if requestErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		category := classifyHistoricalRequestFailure(requestErr)
		return &HistoricalRequestError{
			Code:       requestErr.Code,
			RetryAfter: requestErr.RetryAfter,
			Category:   category,
		}
	}
	return &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
}

// HistoricalNotEntitled reports a historical-data refusal for want of a
// market data permission or subscription. It stands until the account's
// entitlements change, so retrying it only repeats the refusal.
func HistoricalNotEntitled(err error) bool {
	requestErr, ok := errors.AsType[*HistoricalRequestError](err)
	return ok && classifyHistoricalRequestFailure(requestErr) == HistoricalFailureNotEntitled
}

func classifyHistoricalRequestFailure(err *HistoricalRequestError) string {
	if err == nil {
		return HistoricalFailureProtocolRejected
	}
	switch err.Category {
	case HistoricalFailureNotEntitled,
		HistoricalFailureNoData,
		HistoricalFailurePacing,
		HistoricalFailureGatewayUnavailable,
		HistoricalFailureContractUnavailable,
		HistoricalFailureProtocolRejected,
		HistoricalFailureInvalidPayload:
		return err.Category
	}

	upperMessage := strings.ToUpper(err.Message)
	switch err.Code {
	case 354, 10089, 10090, 10091, 10186, 10187:
		return HistoricalFailureNotEntitled
	case 502, 504, 1100, 1300:
		return HistoricalFailureGatewayUnavailable
	case 200:
		return HistoricalFailureContractUnavailable
	case 321, 366:
		return HistoricalFailureProtocolRejected
	}
	if err.Code == 162 {
		switch {
		case strings.Contains(upperMessage, "NO MARKET DATA PERMISSION"),
			strings.Contains(upperMessage, "NOT SUBSCRIBED"),
			strings.Contains(upperMessage, "MARKET DATA SUBSCRIPTION"),
			strings.Contains(upperMessage, "PERMISSION TO USE"):
			return HistoricalFailureNotEntitled
		case strings.Contains(upperMessage, "NO DATA"):
			return HistoricalFailureNoData
		case strings.Contains(upperMessage, "PACING"):
			return HistoricalFailurePacing
		case historicalUnknownContract(err):
			return HistoricalFailureContractUnavailable
		}
	}
	return HistoricalFailureProtocolRejected
}

func cloneSanitizedHistoricalError(err error) error {
	if err == nil {
		return nil
	}
	if requestErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		return &HistoricalRequestError{
			Code:       requestErr.Code,
			RetryAfter: requestErr.RetryAfter,
			Category:   requestErr.Category,
		}
	}
	if validation, ok := errors.AsType[*HistoricalDataValidationError](err); ok {
		return &HistoricalDataValidationError{Reason: validation.Reason}
	}
	return err
}

func (c *Connector) fetchHistoricalDailyBarsWithContract(ctx context.Context, contract Contract, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.IsReady() {
		return nil, fmt.Errorf("IBKR connection not ready")
	}
	contract = normalizeMarketDataContract(contract)
	if contract.Symbol == "" {
		return nil, fmt.Errorf("contract symbol is required")
	}
	symbol := strings.ToUpper(contract.Symbol)
	if _, inactive := c.inactiveReason(MarketDataKeyForContract(contract)); inactive {
		return nil, ErrSymbolInactive
	}
	if lookbackDays <= 0 {
		lookbackDays = 400
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	fallbackPrimary := contract.PrimaryExch
	if detail := c.cachedContractDetail(symbol); detail != nil && detail.ConID != 0 && cachedDetailCanRoute(*detail, contract) {
		candidate := contract
		if c.applyContractDetail(*detail, &candidate) {
			normalizeEquityRouting(&candidate, fallbackPrimary, detail.ValidExchanges)
			if explicitContractRouteMatches(contract, candidate) {
				contract = candidate
			}
		}
	}
	if contract.ConID == 0 {
		// A routed resolution draws its own code 200 per read; the miss
		// backoff that gates the symbol and subscription paths applies here
		// too, keyed by the route.
		routeKey := MarketDataKeyForContract(contract)
		if missErr := c.contractResolutionMissFor(routeKey); missErr != nil {
			c.logDebug("Routed contract details for %s suppressed (%v)", symbol, missErr)
			return nil, missErr
		}
		resolveTimeout := min(timeout, 12*time.Second)
		details, err := c.fetchContractDetailsForContract(contract, resolveTimeout)
		if errors.Is(err, ErrContractNoDefinition) {
			c.recordContractResolutionMiss(routeKey)
			return nil, fmt.Errorf("contract details unresolved for %s: %w", symbol, err)
		}
		if len(details) > 0 {
			for _, detail := range details {
				candidate := contract
				if !c.applyContractDetail(detail, &candidate) {
					continue
				}
				normalizeEquityRouting(&candidate, fallbackPrimary, detail.ValidExchanges)
				if explicitContractRouteMatches(contract, candidate) {
					contract = candidate
					break
				}
			}
			if contract.ConID == 0 {
				c.logWarn("Routed contract details for %s returned no route match (exchange=%s primary=%s currency=%s)",
					symbol, contract.Exchange, contract.PrimaryExch, contract.Currency)
			}
		} else if err != nil {
			c.logDebug("Routed contract details for %s unavailable (%v)", symbol, err)
		}
	}
	return c.fetchHistoricalDailyBarsWithBase(ctx, symbol, contract, fallbackPrimary, lookbackDays, timeout, false, forceWhatToShow)
}

func (c *Connector) fetchHistoricalDailyBarsWithBase(ctx context.Context, symbol string, baseContract Contract, primary string, lookbackDays int, timeout time.Duration, requireConID bool, forceWhatToShow string) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var err error
	timeout, err = historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	requestedContract := baseContract
	// The identity this read inherits from the contract cache; a code 200
	// against it can mean IBKR retired that conID (see refreshRetiredContract).
	cachedConID := 0
	if cached := c.cachedContractDetail(symbol); cached != nil {
		cachedConID = cached.ConID
	}
	graceWindow := contractDetailsLateGrace
	if timeout > 0 {
		if half := timeout / 2; half > 0 && half < graceWindow {
			graceWindow = half
		}
	}

	// ensureContractDetails budget: 30 s. A historical-data fan-out
	// (breadth-spx, 500+ names) puts dozens of reqContractData on the
	// wire alongside reqHistoricalData; even with the rate limiter's
	// per-request dispatcher (no HoL blocking) IBKR can take several
	// seconds to respond per contract under load. The previous 5 s
	// budget tripped on liquid large-cap names whenever the
	// gateway was busy and the awaitContractDetail grace window
	// couldn't recover the late frames in time, surfacing as
	// "contract details unresolved" with primary='' in the daemon log.
	// Up to 30 s aligns with the daemon's contract prewarm
	// (internal/daemon/server.go), but shorter caller budgets stay shorter
	// for prompt-facing screens.
	var resolveErr error
	if baseContract.ConID == 0 && requireConID {
		var fetchErr error
		resolveTimeout := 30 * time.Second
		if timeout > 0 {
			resolveTimeout = min(resolveTimeout, timeout)
		}
		if detail, err := c.ensureContractDetails(symbol, resolveTimeout); err == nil && detail != nil {
			candidate := baseContract
			if c.applyContractDetail(*detail, &candidate) {
				normalizeEquityRouting(&candidate, primary, detail.ValidExchanges)
				if requireConID || explicitContractRouteMatches(requestedContract, candidate) {
					baseContract = candidate
				}
			}
		} else {
			fetchErr, resolveErr = err, err
			late := c.awaitContractDetailCtx(ctx, symbol, graceWindow)
			candidate := baseContract
			if late != nil && c.applyContractDetail(*late, &candidate) {
				normalizeEquityRouting(&candidate, primary, late.ValidExchanges)
				if requireConID || explicitContractRouteMatches(requestedContract, candidate) {
					baseContract = candidate
				}
				c.logInfo("Contract details for %s arrived during grace window (conID=%d)", symbol, late.ConID)
			} else if fetchErr != nil {
				c.logDebug("Contract details for %s unavailable (%v); using static classification hints only", symbol, fetchErr)
			}
		}
	}

	// The only WARN in this chain. A quote-history fallback runs the routed
	// contract and then the bare symbol, and each leg used to warn on both its
	// resolve step and its request step — one unresolvable name produced four
	// identical-in-substance WARN lines per attempt. The intermediate steps are
	// debug; this abort is the caller-visible outcome, and every other leg
	// returns its error for the caller to report.
	if requireConID && baseContract.ConID == 0 {
		if errors.Is(resolveErr, ErrContractNoDefinition) {
			// The broker has answered. The definition-miss backoff owns the
			// retry cadence and already logged the symbol once; a WARN per
			// suppressed read would only repeat it.
			c.logDebug("Historical data request skipped for %s: %v", symbol, resolveErr)
			return nil, fmt.Errorf("contract details unresolved for %s: %w", symbol, resolveErr)
		}
		message := fmt.Sprintf("Historical data request aborted for %s: contract ID unresolved (exchange=%s primary=%s)", symbol, baseContract.Exchange, baseContract.PrimaryExch)
		if summary, emit := c.coalesceContractWarning("historical_unresolved\x00"+symbol+"\x00"+baseContract.Exchange+"\x00"+baseContract.PrimaryExch, contractWarningWindow, message); emit {
			c.logWarn("%s", summary)
		}
		return nil, fmt.Errorf("contract details unresolved for %s (exchange=%s primary=%s)", symbol, baseContract.Exchange, baseContract.PrimaryExch)
	}

	bars, err := c.fetchHistoricalDailyAttempts(ctx, symbol, baseContract, primary, lookbackDays, timeout, forceWhatToShow)
	if err == nil || cachedConID == 0 || baseContract.ConID != cachedConID || !errors.Is(err, ErrContractNoDefinition) {
		return bars, err
	}
	refreshed, ok := c.refreshRetiredContract(symbol, cachedConID, requestedContract, primary, requireConID, min(30*time.Second, timeout))
	if !ok {
		return bars, err
	}
	retryTimeout, timeoutErr := historicalTimeoutWithinContext(ctx, timeout)
	if timeoutErr != nil {
		return bars, err
	}
	return c.fetchHistoricalDailyAttempts(ctx, symbol, refreshed, primary, lookbackDays, retryTimeout, forceWhatToShow)
}

// refreshRetiredContract replaces a cached identity that drew a code 200.
// IBKR re-lists a security under a new conID after some corporate actions;
// the cache would otherwise keep the retired conID and draw the same
// rejection on every read, for good (OKE, conID 10794 to 921971937 in 2026).
// It reports false when the fresh lookup fails or names the rejected conID
// again, so the broker's verdict stands.
func (c *Connector) refreshRetiredContract(symbol string, rejectedConID int, requested Contract, primary string, requireConID bool, timeout time.Duration) (Contract, bool) {
	c.contractMu.Lock()
	if cached, ok := c.contractCache[symbol]; ok && cached.ConID == rejectedConID {
		delete(c.contractCache, symbol)
	}
	c.contractMu.Unlock()
	detail, err := c.ensureContractDetails(symbol, timeout)
	if err != nil || detail == nil || detail.ConID == rejectedConID {
		return Contract{}, false
	}
	candidate := requested
	if !c.applyContractDetail(*detail, &candidate) {
		return Contract{}, false
	}
	normalizeEquityRouting(&candidate, primary, detail.ValidExchanges)
	if !requireConID && !explicitContractRouteMatches(requested, candidate) {
		return Contract{}, false
	}
	// Remember the retired identity so a seed from daemon.db or the other
	// lane cannot bring it back; without this the store kept the old conID
	// and every reconnect drew the same rejection and this warning again.
	c.contractMu.Lock()
	c.recordRetiredContractLocked(strings.ToUpper(strings.TrimSpace(symbol)), rejectedConID)
	c.contractMu.Unlock()
	c.logWarn("Contract identity for %s changed (conID %d -> %d); replaced the cached contract", symbol, rejectedConID, detail.ConID)
	return candidate, true
}

// fetchHistoricalDailyAttempts reads daily bars for a resolved contract,
// walking the whatToShow sequence and the primary-exchange route.
func (c *Connector) fetchHistoricalDailyAttempts(ctx context.Context, symbol string, baseContract Contract, primary string, lookbackDays int, timeout time.Duration, forceWhatToShow string) ([]HistoricalBar, error) {
	type attempt struct {
		contract   Contract
		whatToShow string
		label      string
	}

	var seq []string
	if strings.TrimSpace(forceWhatToShow) != "" {
		cleanWhat, err := normalizeHistoricalWhatToShow(forceWhatToShow)
		if err != nil {
			return nil, err
		}
		seq = []string{cleanWhat}
	} else {
		baseWhat := defaultHistoricalWhat(baseContract.SecType)
		altWhat := alternateHistoricalWhat(baseWhat)
		seq = historicalWhatSequence(baseContract.SecType, baseWhat, altWhat)
	}
	attempts := make([]attempt, 0, len(seq)*2)
	seen := make(map[string]struct{})
	appendAttempt := func(contract Contract, what string) {
		if what == "" {
			return
		}
		key := strings.ToUpper(contract.Exchange) + "|" + strings.ToUpper(what)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		attempts = append(attempts, attempt{
			contract:   contract,
			whatToShow: what,
			label:      fmt.Sprintf("%s/%s", contract.Exchange, what),
		})
	}

	for _, what := range seq {
		appendAttempt(baseContract, what)
	}

	if primary != "" && strings.EqualFold(baseContract.Exchange, "SMART") {
		altContract := baseContract
		altContract.Exchange = primary
		altContract.PrimaryExch = ""
		for _, what := range seq {
			appendAttempt(altContract, what)
		}
	}

	var lastBars []HistoricalBar
	var lastErr error
	for idx, att := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bars, err := c.fetchHistoricalWithContract(ctx, symbol, att.contract, lookbackDays, timeout, att.whatToShow)
		if err != nil {
			if shouldRetryHistorical(err) && idx < len(attempts)-1 {
				c.logWarn("Historical data attempt %s for %s failed (%v); retrying with alternate route", att.label, symbol, err)
				lastErr = err
				continue
			}
			return nil, err
		}
		if len(bars) > 0 {
			if idx > 0 {
				c.logInfo("Historical data for %s recovered via %s", symbol, att.label)
			}
			return bars, nil
		}
		c.logWarn("Historical data for %s returned no rows via %s", symbol, att.label)
		lastBars = bars
	}

	if len(lastBars) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("historical data unavailable for %s", symbol)
	}
	return lastBars, nil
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

func alternateHistoricalWhat(current string) string {
	if strings.EqualFold(current, "TRADES") {
		return "MIDPOINT"
	}
	if strings.EqualFold(current, "MIDPOINT") {
		return "TRADES"
	}
	return current
}

func historicalWhatSequence(secType, baseWhat, altWhat string) []string {
	seq := make([]string, 0, 5)
	appendWhat := func(value string) {
		if value == "" {
			return
		}
		for _, existing := range seq {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		seq = append(seq, value)
	}

	appendWhat(baseWhat)
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK":
		appendWhat("ADJUSTED_LAST")
	case "CASH":
		// FX has no trade tape — don't bother probing TRADES;
		// IBKR rejects with code 162 and the retry would just
		// burn the deadline.
		return seq
	}
	if !strings.EqualFold(baseWhat, altWhat) {
		appendWhat(altWhat)
	}
	return seq
}

func normalizeHistoricalWhatToShow(value string) (string, error) {
	clean := strings.ToUpper(strings.TrimSpace(value))
	switch clean {
	case "TRADES", "MIDPOINT", "ADJUSTED_LAST":
		return clean, nil
	default:
		return "", fmt.Errorf("unsupported historical whatToShow %q", value)
	}
}

func shouldRetryHistorical(err error) bool {
	if hErr, ok := errors.AsType[*HistoricalRequestError](err); ok {
		switch hErr.Code {
		case 162:
			switch classifyHistoricalRequestFailure(hErr) {
			case HistoricalFailurePacing, HistoricalFailureNotEntitled, HistoricalFailureContractUnavailable:
				return false
			}
			// Another route cannot find a contract the broker does not know.
			return !historicalUnknownContract(hErr)
		}
	}
	return false
}

func (c *Connector) fetchHistoricalWithContract(ctx context.Context, symbol string, contract Contract, lookbackDays int, timeout time.Duration, whatToShow string) ([]HistoricalBar, error) {
	return c.fetchHistoricalWithContractOptions(ctx, symbol, contract, lookbackDays, timeout, whatToShow, historicalRequestOptions{})
}

func (c *Connector) fetchHistoricalWithContractOptions(ctx context.Context, symbol string, contract Contract, lookbackDays int, timeout time.Duration, whatToShow string, options historicalRequestOptions) ([]HistoricalBar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout, err := historicalTimeoutWithinContext(ctx, timeout)
	if err != nil {
		return nil, err
	}
	if contract.ConID == 0 {
		c.logDebug("Skipping historical data request for %s: unresolved contract ID (exchange=%s primary=%s)", symbol, contract.Exchange, contract.PrimaryExch)
		return nil, fmt.Errorf("contract ID unresolved for %s", symbol)
	}
	if !options.requireEpoch {
		contract = c.routeListingForRead(contract)
	}
	stallSession := options.session
	if !options.requireEpoch {
		c.mu.RLock()
		conn := c.conn
		c.mu.RUnlock()
		if conn == nil {
			return nil, ErrIBKRUnavailable
		}
		stallSession = HistoricalSessionBinding{connector: c, connection: conn, epoch: conn.BrokerSessionEpoch()}
	}
	if err := c.admitHistoricalRequest(stallSession, time.Now()); err != nil {
		return nil, err
	}
	var req *historicalRequest
	var registeredReqID int
	duration := formatHistoricalDuration(lookbackDays)
	formatDate := options.formatDate
	if formatDate == 0 {
		formatDate = 1
	}
	register := func(id int) {
		registeredReqID = id
		req = c.createHistoricalRequestWithOptions(id, symbol, options)
	}
	var reqID int
	if options.requireEpoch {
		if whatToShow != "FEE_RATE" || formatDate != 2 || !c.HistoricalSessionCurrent(options.session) {
			return nil, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
		}
		reqID, err = options.session.connection.requestHistoricalDailyFeeRateForEpoch(ctx, contract, lookbackDays, options.session.epoch, register)
	} else {
		// Connection's shared monotonic broker namespace is the sole allocator
		// for both requests and orders. The request-local ownership flag below
		// affects only delayed-notice routing; it must not create a second
		// allocator.
		barSize := "1 day"
		if options.chartBarSize != "" {
			barSize = options.chartBarSize
		}
		reqID, err = stallSession.connection.requestHistoricalDataWithIDGuard(ctx, contract, options.endDateTime, duration, barSize, whatToShow, !options.chartOutsideRTH, false, formatDate, false, nil, register)
	}
	if err != nil {
		if registeredReqID != 0 {
			c.failHistoricalRequest(registeredReqID, err)
		}
		return nil, err
	}
	if req == nil {
		req = c.createHistoricalRequestWithOptions(reqID, symbol, options)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-req.result:
		if historicalAnswered(res.err) {
			c.noteHistoricalAnswer(stallSession, time.Now())
		}
		if res.err != nil {
			return nil, res.err
		}
		return res.bars, nil
	case <-ctx.Done():
		c.cancelHistoricalDataBestEffortWithOptions(reqID, options)
		c.failHistoricalRequest(reqID, ctx.Err())
		return nil, ctx.Err()
	case <-timer.C:
		c.cancelHistoricalDataBestEffortWithOptions(reqID, options)
		c.noteHistoricalTimeout(stallSession, timeout, time.Now())
		timeoutErr := fmt.Errorf("historical data timeout for %s after %s: %w", symbol, timeout, context.DeadlineExceeded)
		c.failHistoricalRequest(reqID, timeoutErr)
		return nil, timeoutErr
	}
}

func (c *Connector) cancelHistoricalDataBestEffortWithOptions(reqID int, options historicalRequestOptions) {
	if reqID == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var err error
		if options.requireEpoch {
			err = options.session.connection.cancelHistoricalDataForEpoch(ctx, reqID, options.session.epoch)
		} else {
			err = c.conn.CancelHistoricalData(ctx, reqID)
		}
		if err != nil {
			c.logDebug("Historical cancel reqID=%d skipped/failed: %v", reqID, err)
		}
	}()
}

// OptionIV returns the last valid implied volatility as a fraction. False means
// no observation has been cached; the method performs no broker request.
func (c *Connector) OptionIV(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optIV[symbol]
	return v, ok
}

// OptionIVWithDataType returns the last valid implied-volatility observation
// and model-tick source type. Callers requiring provenance must reject type zero.
func (c *Connector) OptionIVWithDataType(symbol string) (iv float64, dataType int, ok bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	iv, ok = c.optIV[symbol]
	if !ok {
		return 0, 0, false
	}
	return iv, c.optIVDataType[symbol], true
}

// OptionGreeks returns the last valid model-computation Greeks for an option key.
// False means no component has been observed and must not be treated as zero.
func (c *Connector) OptionGreeks(symbol string) (Greeks, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	g, ok := c.optGreeks[symbol]
	return g, ok
}

// GreekComponents says which Greeks a model tick has delivered for an option
// key. A Greek the broker sent as a sentinel stays false, and its value in
// [Greeks] is then zero by default, not an observation.
type GreekComponents struct {
	Delta, Gamma, Theta, Vega bool
}

// OptionGreeksObserved is [Connector.OptionGreeks] with the components the
// broker actually delivered, so a reader can tell an unobserved Greek from a
// zero one. False means no component has been observed.
func (c *Connector) OptionGreeksObserved(symbol string) (Greeks, GreekComponents, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	seen, ok := c.optGreeksSeen[symbol]
	if !ok {
		return Greeks{}, GreekComponents{}, false
	}
	return c.optGreeks[symbol], seen, true
}

// OptionUnderlyingPrice returns the underlying price embedded in the latest
// option model-computation tick. False means no valid price has been observed.
func (c *Connector) OptionUnderlyingPrice(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optUnderlyingPx[symbol]
	return v, ok
}

// OptionQuoteBidAsk returns the last observed bid and ask for an option key.
// It performs no broker request and does not itself determine freshness.
func (c *Connector) OptionQuoteBidAsk(symbol string) (bid, ask float64, ok bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	b, hasB := c.optQuoteBid[symbol]
	a, hasA := c.optQuoteAsk[symbol]
	if !hasB && !hasA {
		return 0, 0, false
	}
	return b, a, true
}

// OptionPrevClose returns the option contract's previous regular-session close.
func (c *Connector) OptionPrevClose(symbol string) (float64, bool) {
	c.optMu.RLock()
	defer c.optMu.RUnlock()
	v, ok := c.optPrevClose[symbol]
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

// CancelOptionIV best-effort cancels an option-IV request; unknown IDs are no-ops.
func (c *Connector) CancelOptionIV(reqID int) {
	if reqID == 0 {
		return
	}
	c.optMu.Lock()
	_, isOption := c.optReqIDs[reqID]
	delete(c.optReqIDs, reqID)
	c.optMu.Unlock()
	if !isOption {
		return
	}
	c.subMu.Lock()
	delete(c.reqIDMap, reqID)
	conn := c.conn
	c.subMu.Unlock()
	if conn != nil && conn.IsConnected() {
		if err := conn.CancelMarketData(reqID); err != nil {
			marketDataLogger.Debugf("%s: CancelOptionIV(reqID=%d): %v", c.name, reqID, err)
		}
	}
}

// SubscribeOptionIV starts option market data keyed by normalized underlying.
func (c *Connector) SubscribeOptionIV(ctx context.Context, symbol string, expiry time.Time, strike float64, right string) (int, error) {
	return c.subscribeOptionIV(ctx, symbol, expiry, strike, right, strings.ToUpper(symbol))
}

// SubscribeOptionIVKeyed starts option market data keyed by exact contract.
func (c *Connector) SubscribeOptionIVKeyed(ctx context.Context, symbol string, expiry time.Time, strike float64, right string) (int, string, error) {
	expStr := expiry.UTC().Format("20060102")
	key := OptionMarketDataKey(symbol, expStr, right, strike)
	reqID, err := c.subscribeOptionIV(ctx, symbol, expiry, strike, right, key)
	if err != nil {
		return 0, "", err
	}
	return reqID, key, nil
}

func (c *Connector) subscribeOptionIV(ctx context.Context, symbol string, expiry time.Time, strike float64, right, routeKey string) (int, error) {
	symbol = strings.ToUpper(symbol)
	if routeKey == "" {
		routeKey = symbol
	}
	if _, inactive := c.inactiveReason(symbol); inactive {
		c.logDebug("Skipping option IV subscription for inactive symbol %s", symbol)
		return 0, ErrSymbolInactive
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !conn.IsConnected() {
		return 0, fmt.Errorf("IBKR connection not available")
	}

	// Format expiry as YYYYMMDD
	expStr := expiry.UTC().Format("20060102")
	reqID, err := conn.RequestOptionsMarketData(ctx, symbol, expStr, strike, strings.ToUpper(right))
	if err != nil {
		return 0, err
	}

	// Map reqID to the requested route key so we can attribute IV updates.
	c.subMu.Lock()
	c.reqIDMap[reqID] = routeKey
	c.subMu.Unlock()
	c.optMu.Lock()
	c.optReqIDs[reqID] = routeKey
	c.optMu.Unlock()

	c.logInfo("Subscribed option IV for %s %s %.2f %s (ReqID: %d, key: %s)", symbol, expStr, strike, right, reqID, routeKey)
	return reqID, nil
}

// handleTickSize processes tick size updates
func (c *Connector) handleTickSize(fields []string) {
	if len(fields) < 4 {
		return
	}

	// Format: [msgID, version, reqID, tickType, size]
	if len(fields) < 5 {
		return
	}
	reqIDStr := fields[2]
	tickTypeStr := fields[3]
	sizeStr := fields[4]

	reqID, _ := strconv.Atoi(reqIDStr)
	tickType, _ := strconv.Atoi(tickTypeStr)
	size, ok := parseTickSize(c.ServerVersion(), tickType, sizeStr)
	if !ok {
		return
	}

	// Find the symbol for this request ID
	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()

	if !exists {
		return
	}

	// Update subscription data based on tick type
	c.subMu.Lock()
	defer c.subMu.Unlock()

	sub, exists := c.subscriptions[symbol]
	if !exists {
		return
	}

	// Mark observed on any size tick.
	sub.Observed = true
	observedAt := time.Now()

	// IBKR tick types: 0=BID_SIZE, 3=ASK_SIZE, 8=VOLUME (cumulative day total).
	// 21=average volume, delivered by the Misc Stats generic-tick bundle (165).
	// Delayed subscriptions use 69/70/74 for bid size / ask size / volume.
	// 5=LAST_SIZE is intentionally dropped — too noisy and not surfaced.
	// 27=callOpenInterest, 28=putOpenInterest. On option-leg subscriptions,
	// the gateway emits a zero-valued companion tick for the opposite right,
	// so only the tick matching Subscription.Right may commit OpenInt. On
	// right-less stock/ETF subscriptions these ticks are aggregate option OI;
	// no consumer reads that value from this slot, so dropping it is deliberate.
	switch tickType {
	case 0, 69:
		sub.BidSize = size
	case 3, 70:
		sub.AskSize = size
	case 8, 74:
		if size < 0 {
			return
		}
		sub.Volume = size
		sub.VolumeObserved = true
		sub.VolumeAt = observedAt
	case 21:
		sub.AvgVolume = size
	case 27:
		if sub.Right == "C" {
			sub.OpenInt = size
			sub.OpenIntObserved = true
		}
	case 28:
		if sub.Right == "P" {
			sub.OpenInt = size
			sub.OpenIntObserved = true
		}
	case 89:
		// Shortable share count, delivered for the generic-tick-236
		// request (TWS build 974+). Feeds the borrow-inventory market-
		// event flags. ShortableObserved means "a share COUNT landed" —
		// never the tick-46 difficulty level, whose 0–3 float would read
		// as ≤1000 shares and fire false Borrow-scarce flags.
		sub.ShortableShares = size
		sub.ShortableObserved = true
		sub.ShortableTickAt = observedAt
	}
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
}

// handleTickString processes IBKR tick-string updates. Tick type 45 carries
// the last timestamp as Unix seconds; tick type 233 (RTVolume) carries a
// semicolon-delimited real-time volume payload whose cumulative-volume field
// is the most reliable intraday volume source for some live subscriptions.
func (c *Connector) handleTickString(fields []string) {
	if len(fields) < 5 {
		return
	}
	reqID, err := strconv.Atoi(fields[2])
	if err != nil {
		return
	}
	tickType, err := strconv.Atoi(fields[3])
	if err != nil {
		return
	}
	value := strings.TrimSpace(fields[4])
	if value == "" {
		return
	}

	c.subMu.RLock()
	symbol, exists := c.reqIDMap[reqID]
	c.subMu.RUnlock()
	if !exists {
		return
	}

	c.subMu.Lock()
	defer c.subMu.Unlock()
	sub, ok := c.subscriptions[symbol]
	if !ok || sub.ReqID != reqID {
		return
	}
	priceObserved := false
	switch tickType {
	case 45, 88:
		sec, err := strconv.ParseInt(value, 10, 64)
		if err != nil || sec <= 0 {
			return
		}
		sub.LastTradeTime = time.Unix(sec, 0)
	case 233:
		last, volume, ts, ok := parseRTVolumeTick(value, c.ServerVersion())
		if !ok {
			return
		}
		if last > 0 {
			sub.LastPrice = last
			priceObserved = true
		}
		if volume > 0 {
			sub.Volume = volume
		}
		if !ts.IsZero() {
			sub.LastTradeTime = ts
		}
	default:
		return
	}
	observedAt := time.Now()
	sub.LastTime = observedAt
	sub.LastTickAt = observedAt
	if priceObserved {
		sub.LastPriceTickAt = observedAt
	}
	sub.Observed = true
}

func parseRTVolumeTick(value string, serverVersion int) (last float64, volume int64, ts time.Time, ok bool) {
	parts := strings.Split(value, ";")
	if len(parts) < 4 {
		return 0, 0, time.Time{}, false
	}
	last, _ = strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if v, parsed := parseTickSize(serverVersion, 8, strings.TrimSpace(parts[3])); parsed {
		volume = v
	}
	rawTime := strings.TrimSpace(parts[2])
	if rawTime != "" {
		if n, err := strconv.ParseInt(rawTime, 10, 64); err == nil && n > 0 {
			if n > 10_000_000_000 {
				ts = time.UnixMilli(n)
			} else {
				ts = time.Unix(n, 0)
			}
		}
	}
	return last, volume, ts, last > 0 || volume > 0 || !ts.IsZero()
}

// parseTickSize reads the broker's decimal quantity without guessing a scale
// from its magnitude. Protocol 203 can report shares or lots according to the
// TWS setting; neither the server version nor a large value proves the unit.
// The existing integer read model truncates fractional quantities toward zero.
func parseTickSize(_, _ int, raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 128 {
		return 0, false
	}
	if size, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return size, size >= 0
	}
	// Enough precision for every accepted mantissa, including values near
	// MaxInt64. Float64 conversion can round a valid decimal across that bound.
	decimal, _, err := big.ParseFloat(raw, 10, 512, big.ToZero)
	if err != nil || decimal.IsInf() || decimal.Sign() < 0 || decimal.Cmp(big.NewFloat(0x1p63)) >= 0 {
		return 0, false
	}
	size, _ := decimal.Int64()
	return size, true
}

// handlePosition processes position updates
func (c *Connector) handlePosition(fields []string) {
	if len(fields) < 8 {
		return
	}

	// Fields: version, account, symbol, secType, expiry, strike, right, multiplier, exchange, currency, localSymbol, tradingClass, position, avgCost
	symbol := fields[2]
	positionStr := fields[12]
	avgCostStr := fields[13]

	c.logDebug("Position update - Symbol: %s, Position: %s, AvgCost: %s",
		symbol, positionStr, avgCostStr)
}

// handlePortfolioValue processes portfolio updates
func (c *Connector) handlePortfolioValue(fields []string) {
	if len(fields) < 18 {
		return
	}

	// Extract relevant fields
	symbol := fields[1]
	position := fields[6]
	marketPrice := fields[7]
	marketValue := fields[8]
	avgCost := fields[9]
	unrealizedPnL := fields[10]
	realizedPnL := fields[11]

	c.logDebug("Portfolio update - Symbol: %s, Position: %s, Price: %s, Value: %s, UnrealizedPnL: %s, RealizedPnL: %s, AvgCost: %s",
		symbol, position, marketPrice, marketValue, unrealizedPnL, realizedPnL, avgCost)
}

// handleOrderStatus processes order status updates
func (c *Connector) handleOrderStatus(fields []string) {
	if len(fields) < 3 {
		return
	}

	start := 1
	if len(fields) > 3 && isNumeric(fields[1]) && isNumeric(fields[2]) {
		start = 2
	}
	if len(fields) <= start+3 {
		return
	}

	orderID := ""
	status := ""
	filled := "0"
	remaining := "0"
	avgFillPrice := "0"
	lastFillPrice := "0"
	whyHeld := ""
	if len(fields) > 1 && fields[1] == "protobuf" {
		orderID = summaryFieldValue(fields, "orderId=")
		status = summaryFieldValue(fields, "status=")
		filled = summaryFieldValue(fields, "filled=")
		remaining = summaryFieldValue(fields, "remaining=")
		avgFillPrice = summaryFieldValue(fields, "avgFillPrice=")
		lastFillPrice = summaryFieldValue(fields, "lastFillPrice=")
		whyHeld = summaryFieldValue(fields, "whyHeld=")
	} else {
		orderID = fields[start]
		status = fields[start+1]
		filled = fields[start+2]
		remaining = fields[start+3]
		if len(fields) > start+4 {
			avgFillPrice = fields[start+4]
		}
		// EDecoder: permId, parentId, lastFillPrice, clientId, whyHeld.
		if len(fields) > start+7 {
			lastFillPrice = fields[start+7]
		}
		if len(fields) > start+9 {
			whyHeld = fields[start+9]
		}
	}
	if orderID == "" || status == "" {
		return
	}

	filledQty, _ := strconv.ParseFloat(filled, 64)
	remainingQty, _ := strconv.ParseFloat(remaining, 64)
	avgPx, _ := strconv.ParseFloat(avgFillPrice, 64)
	lastPx, _ := strconv.ParseFloat(lastFillPrice, 64)

	c.logOrderStatus(orderID, status, filledQty, remainingQty, avgPx)

	c.orderMu.Lock()
	internalID, ok := c.brokerOrderIndex[orderID]
	if !ok {
		// Fallback: try direct lookup using broker ID as key (some tests store that way)
		internalID = orderID
	}
	order, exists := c.openOrders[internalID]
	if !exists {
		c.orderMu.Unlock()
		return
	}

	order.BrokerID = orderID
	order.FilledQty = filledQty
	if avgPx > 0 {
		order.FilledPrice = avgPx
	} else if lastPx > 0 {
		order.FilledPrice = lastPx
	}
	order.UpdatedAt = time.Now()
	order.Status = mapIBOrderStatus(status, filledQty, remainingQty)
	if whyHeld != "" {
		order.Reason = whyHeld
	}

	if order.Status == OrderStatusFilled && order.FilledAt == nil {
		now := time.Now()
		order.FilledAt = &now
	}
	if order.Status == OrderStatusCancelled && order.CancelledAt == nil {
		now := time.Now()
		order.CancelledAt = &now
	}

	// Remove from open orders once terminal
	terminal := isTerminalOrderStatus(order.Status)
	if terminal {
		delete(c.openOrders, internalID)
		delete(c.brokerOrderIndex, orderID)
	}

	c.orderMu.Unlock()

	// Drop the log-dedupe signature outside orderMu so a later frame or a
	// reused broker id logs fresh at INFO instead of being swallowed as a
	// repeat.
	if terminal {
		c.forgetOrderStatusLog(orderID)
	}
}

// logOrderStatus emits the order-status line, demoting verbatim repeats to
// Debug. IBKR re-sends orderStatus frames for unchanged working orders many
// times per second, so only a change in status/filled/remaining reaches INFO;
// the steady-state churn stays at Debug, which the default level drops. This
// governs the log line alone — state tracking in handleOrderStatus is
// unaffected.
func (c *Connector) logOrderStatus(orderID, status string, filled, remaining, avgPx float64) {
	const format = "Order status - ID: %s, Status: %s, Filled: %.4f, Remaining: %.4f, AvgPrice: %.4f"
	if c.orderStatusChanged(orderID, orderStatusLogSignature(status, filled, remaining)) {
		c.logInfo(format, orderID, status, filled, remaining, avgPx)
		return
	}
	c.logDebug(format, orderID, status, filled, remaining, avgPx)
}

// orderStatusLogSignature is the dedupe key for the order-status log line:
// only a change in one of these fields is worth an INFO line. avgFillPrice is
// omitted deliberately — it moves only alongside filled/remaining.
func orderStatusLogSignature(status string, filled, remaining float64) string {
	return fmt.Sprintf("%s|%.4f|%.4f", status, filled, remaining)
}

// orderStatusChanged reports whether this order-status frame differs from the
// last one logged for orderID, recording the new signature when it does. True
// means the frame earns an INFO line; false means a verbatim repeat that
// belongs at Debug.
func (c *Connector) orderStatusChanged(orderID, sig string) bool {
	c.orderStatusLogMu.Lock()
	defer c.orderStatusLogMu.Unlock()
	if c.orderStatusLogSig == nil {
		c.orderStatusLogSig = make(map[string]string)
	} else if c.orderStatusLogSig[orderID] == sig {
		return false
	}
	c.orderStatusLogSig[orderID] = sig
	return true
}

// forgetOrderStatusLog drops the dedupe signature for a terminal or removed
// order so its slot does not linger in the map and a later reused broker id
// logs fresh.
func (c *Connector) forgetOrderStatusLog(orderID string) {
	c.orderStatusLogMu.Lock()
	delete(c.orderStatusLogSig, orderID)
	c.orderStatusLogMu.Unlock()
}

func (c *Connector) notifyOrderLifecycleFrom(conn *Connection, epoch uint64, fields []string) {
	c.notifyOrderLifecycleReceiptFrom(conn, epoch, fields, previewStatusOrdinary)
}

func (c *Connector) notifyOrderLifecycleReceiptFrom(conn *Connection, epoch uint64, fields []string, disposition previewStatusDisposition) {
	if disposition == previewStatusIgnore {
		return
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if !ok {
		return
	}
	if ev.WhatIf {
		return
	}
	if ev.Type == OrderLifecycleEventExecDetails && ev.RequestID > 0 {
		// An execDetails with a positive request ID answers reqExecutions. It
		// is inventory for the flight that asked, never a live fill callback,
		// so it must not reach the order journal.
		c.deliverRequestedExecution(ev)
		return
	}
	origin := ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}
	// The reader holds the publication read side (rlockPublication).
	defer c.rlockEvidenceForOrderFrame(ev.Type)()
	current := c.SessionReceiptCurrent(origin)
	if disposition == previewStatusUncertain {
		c.dispatchOrderLifecycleReceiptUnderBarrier(origin, ev, current, true)
		return
	}
	if current && ev.Type == OrderLifecycleEventStatus {
		c.handleOrderStatus(fields)
	}
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, current)
}

func (c *Connector) isWhatIfOrderID(orderID int) bool {
	if c == nil || orderID <= 0 {
		return false
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	return conn != nil && conn.IsWhatIfOrderID(orderID)
}

// ReportedOwnOrderForSession returns what the broker reported with this
// client's open order id on binding's socket generation (permanent ID,
// account, reference), and whether it reported it there; a binding to an
// earlier generation or another Connector sees no report. A caller changing
// an order it did not place checks the report names that order (the claim
// checks again under its lock, OrderChangeIdentity).
func (c *Connector) ReportedOwnOrderForSession(binding ConnectorSessionBinding, id int) (ReportedOwnOrder, bool) {
	if c == nil || binding.connector != c || binding.connection == nil {
		return ReportedOwnOrder{}, false
	}
	return binding.connection.reportedOwnOrderAtEpoch(id, binding.epoch)
}

// PlacedOrderID reports whether this Connector placed the broker order id
// as a new order, as opposed to an order an earlier process or another app
// placed and this one only changed. The set lives as long as the Connector.
func (c *Connector) PlacedOrderID(id int) bool {
	if c == nil || id <= 0 {
		return false
	}
	c.orderMu.RLock()
	defer c.orderMu.RUnlock()
	_, placed := c.placedOrderIDs[id]
	return placed
}

// isKnownBrokerOrderID reports whether id names a broker order this
// connector owns: a journaled/open order or an in-flight WhatIf preview.
// Used to keep request-scoped notice recovery off order-scoped msg-204
// errors when the two integer id spaces collide.
func (c *Connector) isKnownBrokerOrderID(id int) bool {
	if c == nil || id <= 0 {
		return false
	}
	brokerID := strconv.Itoa(id)
	c.orderMu.RLock()
	_, indexed := c.brokerOrderIndex[brokerID]
	_, direct := c.openOrders[brokerID]
	c.orderMu.RUnlock()
	return indexed || direct || c.isWhatIfOrderID(id)
}

func (c *Connector) notifyOrderErrorLifecycleUnderBarrier(origin ConnectorSessionBinding, orderID, code int, message, advancedRejectJSON string) {
	if orderID <= 0 || code == 0 || orderWhatIfInformationalError(code) {
		return
	}
	brokerID := strconv.Itoa(orderID)
	c.orderMu.RLock()
	_, indexed := c.brokerOrderIndex[brokerID]
	_, direct := c.openOrders[brokerID]
	_, staged := c.stagedOrderIDs[orderID]
	c.orderMu.RUnlock()
	if !indexed && !direct && !staged {
		return
	}
	message = orderBrokerErrorMessage(code, message, advancedRejectJSON)
	ev := OrderLifecycleEvent{
		Type:      OrderLifecycleEventError,
		Staged:    staged && !indexed && !direct,
		OrderID:   orderID,
		ErrorCode: code,
		Status:    orderBrokerErrorStatus(code),
		Message:   message,
	}
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, c.SessionReceiptCurrent(origin))
}

func (c *Connector) dispatchOrderLifecycle(ev OrderLifecycleEvent) {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	epoch := uint64(0)
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	c.dispatchOrderLifecycleFrom(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, ev)
}

func (c *Connector) dispatchOrderLifecycleFrom(origin ConnectorSessionBinding, ev OrderLifecycleEvent) {
	c.publicationBarrier.RLock()
	defer c.publicationBarrier.RUnlock()
	defer c.rlockEvidenceForOrderFrame(ev.Type)()
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, c.SessionReceiptCurrent(origin))
}

func (c *Connector) dispatchOrderLifecycleUnderBarrier(origin ConnectorSessionBinding, ev OrderLifecycleEvent, current bool) {
	c.dispatchOrderLifecycleReceiptUnderBarrier(origin, ev, current, false)
}

func (c *Connector) dispatchOrderLifecycleReceiptUnderBarrier(origin ConnectorSessionBinding, ev OrderLifecycleEvent, current, uncertain bool) {
	c.orderLifecycleGeneration.Add(1)
	c.orderLifecycleMu.RLock()
	handlers := append([]orderLifecycleHandlerEntry(nil), c.orderLifecycle...)
	c.orderLifecycleMu.RUnlock()
	receipt := OrderLifecycleReceipt{Session: origin, Event: ev, Uncertain: uncertain}
	for _, handler := range handlers {
		if handler.receipt != nil {
			handler.receipt(receipt)
		} else if current && !uncertain && handler.legacy != nil {
			handler.legacy(ev)
		}
	}
}

func orderBrokerErrorStatus(code int) string {
	switch code {
	case 103, 110, 201:
		return "Rejected"
	case 202:
		return "Cancelled"
	default:
		return ""
	}
}

func orderBrokerErrorMessage(code int, message, advancedRejectJSON string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		message = getErrorDescription(code)
	}
	if advancedRejectJSON = strings.TrimSpace(advancedRejectJSON); advancedRejectJSON != "" {
		if message != "" {
			message += "; "
		}
		message += "advanced_reject_json=" + advancedRejectJSON
	}
	if message == "" {
		return fmt.Sprintf("broker error %d", code)
	}
	return fmt.Sprintf("broker error %d: %s", code, message)
}

// AcquireBriefQuote ensures a market-data subscription exists for symbol
// without disturbing a shared line held by another subscriber (such as
// subManager or display). The returned release function unsubscribes only when
// no external subscriber and no other brief reader remain.
//
// The reader is counted under the same lock hold that finds or records the
// line, and release decides and removes it under one lock hold too: a brief
// reader that saw another subscriber's line as its own, or a release racing
// a new subscriber, had cancelled a stream still in use.
func (c *Connector) AcquireBriefQuote(ctx context.Context, symbol string, fields []string) (func(), error) {
	if c == nil {
		return func() {}, ErrIBKRUnavailable
	}
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	c.subMu.Lock()
	sub := c.subscriptions[sym]
	if sub != nil {
		sub.addQuoteReader(briefQuoteReader)
	}
	c.subMu.Unlock()
	var err error
	if sub == nil {
		if c.briefQuoteOpenHook != nil {
			c.briefQuoteOpenHook()
		}
		sub, err = c.subscribeMarketData(ctx, sym, fields, briefQuoteReader)
	}
	if sub == nil {
		return func() {}, err
	}
	return sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.unsubscribeQuoteReader(ctx, sym, nil, sub, briefQuoteReader)
	}), err
}

// MarketDataForSymbol returns a detached point-in-time copy of one symbol's
// cached market data without copying the entire subscription map.
func (c *Connector) MarketDataForSymbol(symbol string) (*MarketData, bool) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	sub, ok := c.subscriptions[symbol]
	if !ok || sub == nil {
		return nil, false
	}
	return c.snapshotSubscriptionLocked(symbol, sub), true
}

// MarketDataSnapshot returns a detached point-in-time copy of all locally
// tracked streaming subscriptions. The returned map and MarketData values may
// be mutated by the caller. Zero fields can represent data not yet observed.
// Timestamp carries the subscription's bookkeeping clock, which is seeded at
// subscribe time; LastTickAt is the any-tick liveness clock; LastPriceTickAt
// is the accepted-price observation clock. The latter two are zero until their
// respective tick class arrives. None guarantees broker-source freshness.
func (c *Connector) MarketDataSnapshot() map[string]*MarketData {
	c.subMu.RLock()
	defer c.subMu.RUnlock()

	data := make(map[string]*MarketData, len(c.subscriptions))
	for symbol, sub := range c.subscriptions {
		data[symbol] = c.snapshotSubscriptionLocked(symbol, sub)
	}
	return data
}

func (c *Connector) snapshotSubscriptionLocked(symbol string, sub *Subscription) *MarketData {
	dataType := c.subscriptionDataType(sub)
	if sub.previousQuote != nil && sub.LastPriceTickAt.IsZero() {
		dataType = sub.previousDataType
		sub = sub.previousQuote
	}
	return &MarketData{
		FeedType:        dataType,
		Symbol:          symbol,
		Currency:        subscriptionCurrency(sub),
		Bid:             sub.Bid,
		Ask:             sub.Ask,
		Last:            sub.LastPrice,
		MarkPrice:       sub.MarkPrice,
		BidSize:         int(sub.BidSize),
		AskSize:         int(sub.AskSize),
		Volume:          sub.Volume,
		VolumeObserved:  sub.VolumeObserved,
		VolumeAt:        sub.VolumeAt,
		AvgVolume:       sub.AvgVolume,
		LastTickAt:      sub.LastTickAt,
		LastPriceTickAt: sub.LastPriceTickAt,
		LastAt:          sub.LastAt, BidAt: sub.BidAt, AskAt: sub.AskAt, MarkAt: sub.MarkAt, CloseAt: sub.CloseAt,
		LastTradeTime:     sub.LastTradeTime,
		OpenInt:           sub.OpenInt,
		OpenIntObserved:   sub.OpenIntObserved,
		ShortableShares:   sub.ShortableShares,
		ShortableObserved: sub.ShortableObserved,
		ShortableTickAt:   sub.ShortableTickAt,
		Close:             sub.PrevClose,
		Open:              sub.Open,
		High:              sub.High,
		Low:               sub.Low,
		Week13Low:         sub.Week13Low,
		Week13High:        sub.Week13High,
		Week26Low:         sub.Week26Low,
		Week26High:        sub.Week26High,
		Week52Low:         sub.Week52Low,
		Week52High:        sub.Week52High,
		IV:                sub.IV,
		BidYield:          cloneYield(sub.bidYield),
		AskYield:          cloneYield(sub.askYield),
		LastYield:         cloneYield(sub.lastYield),
		Timestamp:         sub.LastTime,
	}
}

// subscriptionCurrency is the currency a subscription's prices are in: the
// contract it was sent with, as the read route left it. Empty when unknown.
func subscriptionCurrency(sub *Subscription) string {
	switch {
	case sub.readCurrency != "":
		return sub.readCurrency
	case sub.replaySpec != nil && sub.replaySpec.contract.Currency != "":
		return sub.replaySpec.contract.Currency
	}
	return sub.exactContract.Currency
}

func isNumeric(value string) bool {
	if value == "" {
		return false
	}
	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return true
	}
	return false
}

func mapIBOrderType(orderType string) OrderType {
	switch strings.ToUpper(orderType) {
	case "MKT":
		return OrderTypeMarket
	case "LMT":
		return OrderTypeLimit
	case "STP":
		return OrderTypeStop
	case "STP LMT", "STPLMT":
		return OrderTypeStopLimit
	case "MOC":
		return OrderTypeMOC
	case "LOC":
		return OrderTypeLOC
	case "PEG MID", "PEGMID", "PEGMIDPT":
		return OrderTypePegMid
	default:
		return OrderType(strings.ToUpper(orderType))
	}
}

func mapIBTimeInForce(tif string) TimeInForce {
	switch strings.ToUpper(tif) {
	case "DAY":
		return TimeInForceDay
	case "GTC":
		return TimeInForceGTC
	case "IOC":
		return TimeInForceIOC
	case "FOK":
		return TimeInForceFOK
	case "GTD":
		return TimeInForceGTD
	case "OPG":
		return TimeInForceOPG
	default:
		return TimeInForce(strings.ToUpper(tif))
	}
}

func mapIBOrderStatus(status string, filled, remaining float64) OrderStatus {
	s := strings.ToLower(status)
	switch s {
	case "pendingsubmit", "apipending":
		return OrderStatusPending
	case "presubmitted":
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		return OrderStatusSubmitted
	case "submitted", "pendingcancel":
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		if remaining == 0 && filled > 0 {
			return OrderStatusFilled
		}
		return OrderStatusSubmitted
	case "partiallyfilled":
		return OrderStatusPartial
	case "filled":
		return OrderStatusFilled
	case "cancelled", "apicancelled":
		return OrderStatusCancelled
	case "inactive", "rejected", "error":
		return OrderStatusRejected
	case "expired":
		return OrderStatusExpired
	case "completed":
		return OrderStatusFilled
	default:
		if remaining == 0 && filled > 0 {
			return OrderStatusFilled
		}
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		return OrderStatus(strings.ToUpper(status))
	}
}

func isTerminalOrderStatus(status OrderStatus) bool {
	switch status {
	case OrderStatusFilled, OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired:
		return true
	default:
		return false
	}
}
