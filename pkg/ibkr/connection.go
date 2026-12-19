// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"math/rand"
	"net"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osauer/canary/v4/pkg/ibkr/internal/logging"
)

// ConnectionStatus identifies the lifecycle state of a [Connection].
type ConnectionStatus int

const (
	// StatusDisconnected means no protocol session is established.
	StatusDisconnected ConnectionStatus = iota
	// StatusConnecting means a connection or handshake is in progress.
	StatusConnecting
	// StatusConnected means the protocol session is ready.
	StatusConnected
	// StatusReconnecting means recovery of a lost session is in progress.
	StatusReconnecting
	// StatusFailed means the most recent connection attempt failed.
	StatusFailed
)

const (
	// defaultStartupReadBudget bounds the wait for nextValidId after
	// START_API. IB Gateway sends the whole startup burst within milliseconds,
	// a large account's open orders included; the budget leaves room for a
	// slow machine and stays inside the daemon's 12 s handshake watchdog.
	defaultStartupReadBudget = 5 * time.Second
	// startupAccountsGrace bounds the wait for managedAccounts once
	// nextValidId is in. IB Gateway sends the accounts first; the grace keeps
	// the one-second window the startup read had before 2026-10-19 for one
	// that sends them after, without spending the whole budget on a Gateway
	// that never does.
	startupAccountsGrace = time.Second
	// startupMessageCap bounds the startup read for a Gateway that streams
	// without ever sending nextValidId: two messages per open order leaves
	// room for thousands of open orders.
	startupMessageCap = 10000
)

var (
	errStartAPIFailed  = errors.New("ibkr start api failure")
	errHandshakeNoData = errors.New("ibkr handshake: no response")
	// errNoNextValidID marks a START_API the Gateway answered without
	// nextValidId; SessionStartFailure reports it.
	errNoNextValidID = errors.New("nextValidId not received during startup")
	// errClientIDInUse marks the IBKR code-326 client-ID collision.
	errClientIDInUse = errors.New("IBKR: client ID already in use")
	// ErrRejectedBeforeHandshake marks a connect attempt the listener ended
	// before the API handshake exchanged a byte: the TCP connection was
	// accepted and then closed or reset — at the dial, at the first socket
	// option, on the version-descriptor write, or in place of the reply.
	// TWS and IB Gateway do this while their API is turning clients away
	// (an unfinished login, a pending incoming-connection prompt, a
	// trusted-IP rule), and so does an OS firewall that resets accepted
	// connections to the app. A refused or timed-out dial is not this
	// error: there, nothing answered. Test with errors.Is.
	ErrRejectedBeforeHandshake = errors.New("listener ended the connection before the API handshake")
	ibkrLogger                 = logging.Component("IBKR")
	connectLogger              = logging.Component("IBKR Connect")
	wireLogger                 = logging.Component("IBKR Wire")
	handshakeLogger            = logging.Component("IBKR Handshake")
	portfolioLogger            = logging.Component("IBKR Portfolio")
	marketLogger               = logging.Component("IBKR MarketData")
)

func clientIDInUseError(clientID int, gatewayMsg string) error {
	msg := fmt.Sprintf("gateway client ID %d is already in use; stop the stale IBKR API client or choose a free [gateway].client_id", clientID)
	if strings.TrimSpace(gatewayMsg) != "" {
		msg += ": " + strings.TrimSpace(gatewayMsg)
	}
	return fmt.Errorf("%w: %s", errClientIDInUse, msg)
}

// String returns the uppercase name of s, or "UNKNOWN" for an unrecognized value.
func (s ConnectionStatus) String() string {
	switch s {
	case StatusDisconnected:
		return "DISCONNECTED"
	case StatusConnecting:
		return "CONNECTING"
	case StatusConnected:
		return "CONNECTED"
	case StatusReconnecting:
		return "RECONNECTING"
	case StatusFailed:
		return "FAILED"
	default:
		return "UNKNOWN"
	}
}

// ConnectionConfig configures one TWS or IB Gateway protocol session.
type ConnectionConfig struct {
	Host     string
	Port     int
	ClientID int
	Account  string

	// PacketLogPath enables sensitive packet logging; %d expands to the client ID.
	PacketLogPath string
	LogWireHex    bool // LogWireHex emits account-sensitive raw protocol frames.

	// WireInterceptor records frames; nil uses the environment configuration.
	WireInterceptor *WireInterceptor

	// FXRateToBase supplies base-per-currency rates the broker's own ExchangeRate
	// row cannot: TWS reports 1 for every currency on a live EUR-base account. It
	// runs under the portfolio locks, so it must not touch the network; nil means
	// the stream's rate is all there is.
	FXRateToBase func(base, currency string) (float64, bool)

	// startAPI retry settings for the configured client ID.
	MaxClientIDRetries int // Max attempts for transient startAPI failures (default 5)

	// Reconnection settings (from hedge patterns)
	// ManagedConnectionLogging delegates outage warnings to the owner: failed
	// connection attempts, startAPI retries and a lost session (EOF, reset,
	// failed heartbeat send, heartbeat timeout, disconnect) log at debug, and
	// the owner reports the outage once. Protocol faults such as an oversized
	// frame or a TLS alert still log at error. Returned errors and connection state are unchanged; standalone
	// callers default to warnings.
	ManagedConnectionLogging bool
	AutoReconnect            bool
	MaxRetries               int
	InitialDelay             time.Duration // Initial reconnect delay (5s)
	MaxDelay                 time.Duration // Max reconnect delay (60s)
	BackoffMultiplier        float64       // Exponential backoff multiplier (2.0)
	Jitter                   bool          // Add random jitter to delays

	// ConnectTimeout bounds each connection attempt; HeartbeatInterval paces
	// the liveness check, which ends a session that answers nothing for two
	// intervals.
	ConnectTimeout    time.Duration
	HeartbeatInterval time.Duration

	// UseTLS picks the first transport tried; EnableTLSFallback retries with
	// the other one when the handshake returns no data. TLSInsecureSkipVerify
	// and TLSServerName configure certificate checks.
	UseTLS                bool
	EnableTLSFallback     bool
	TLSInsecureSkipVerify bool
	TLSServerName         string
}

// RawPosition contains the latest broker-reported values for one position.
type RawPosition struct {
	ValuationAt   time.Time
	Account       string
	Contract      Contract
	Position      float64
	MarketPrice   float64
	MarketValue   float64
	AverageCost   float64
	UnrealizedPNL float64
	RealizedPNL   float64
}

// Contract identifies an instrument in TWS wire requests.
type Contract struct {
	ConID        int
	Symbol       string
	SecType      string  // STK, OPT, FUT, etc.
	Expiry       string  // For options/futures
	Strike       float64 // For options
	Right        string  // P or C for options
	Multiplier   int
	Exchange     string
	PrimaryExch  string // Primary exchange for routing
	Currency     string
	LocalSymbol  string
	TradingClass string
	SecIDType    string
	SecID        string
	ComboLegs    []ComboLeg
	// BondRules is a BOND line's size and price grid from its contract
	// details; every BOND order must carry it (NewBondLimitOrder).
	BondRules *BondOrderRules
}

// ComboLeg is one exact contract inside an IBKR BAG contract. Ratio is a
// positive integer; Action describes the BAG's held direction. A parent SELL
// order reverses these actions to close or reduce the strategy.
type ComboLeg struct {
	ConID     int
	Ratio     int
	Action    string
	Exchange  string
	OpenClose int
}

// DefaultConfig returns a new connection configuration with package defaults.
func DefaultConfig() *ConnectionConfig {
	return &ConnectionConfig{
		Host:                  "127.0.0.1",
		Port:                  4001, // IB Gateway port
		ClientID:              1,
		MaxClientIDRetries:    5,
		AutoReconnect:         true,
		MaxRetries:            10,
		InitialDelay:          5 * time.Second,
		MaxDelay:              60 * time.Second,
		BackoffMultiplier:     2.0,
		Jitter:                true,
		ConnectTimeout:        10 * time.Second,
		HeartbeatInterval:     30 * time.Second,
		UseTLS:                false,
		EnableTLSFallback:     true,
		TLSInsecureSkipVerify: true,
		TLSServerName:         "",
		LogWireHex:            false,
	}
}

func lookupEnvBool(key string) (bool, bool) {
	if val, ok := os.LookupEnv(key); ok {
		s := strings.TrimSpace(strings.ToLower(val))
		switch s {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off", "":
			return false, true
		default:
			return false, true
		}
	}
	return false, false
}

func (c *Connection) tlsAttempts() []bool {
	if c == nil || c.config == nil {
		return []bool{false}
	}
	base := c.config.UseTLS
	seq := []bool{base}
	if c.config.EnableTLSFallback {
		seq = append(seq, !base)
	}
	return seq
}

// Connection owns one TWS protocol session and its request and receipt state.
type Connection struct {
	// marketDataDefaultMode records successful reqMarketDataType writes under
	// transportMu. A request-local override is framed with its restore inside
	// that same transport section, so concurrent requests cannot inherit it.
	marketDataDefaultMode int
	marketDataModeEpoch   uint64
	marketDataModeDirty   bool

	displayChanged func()
	// readerLoad is the reader goroutine's share of the time spent processing
	// frames; lastInboundMsgID names the frame it is processing.
	readerLoad           readerLoad
	lastInboundMsgID     atomic.Int32
	displayAccount       string
	displayAccountValues map[string]string
	accountValueTimes    map[string]time.Time // guarded by accountMu
	config               *ConnectionConfig
	status               ConnectionStatus
	statusMu             sync.RWMutex

	// Connection state
	connectedAt time.Time
	// lastHeartbeatNano holds the most recent heartbeat time as Unix
	// nanoseconds. Stored atomically so the per-message read path doesn't
	// need to take statusMu.Lock just to bump the timestamp — readers were
	// previously serialised behind every inbound tick.
	lastHeartbeatNano atomic.Int64
	errorCount        int
	lastError         error

	// failedWrites carries a send's failed write to heartbeatMonitor, which
	// ends the session; see endSessionAfterFailedWrite.
	failedWrites chan failedWriteReport

	// Reconnection control
	reconnectChan chan struct{}
	stopChan      chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup

	// TCP connection
	conn    net.Conn
	reader  *bufio.Reader
	writer  *bufio.Writer
	scanner *bufio.Scanner

	// Protocol state
	serverVersion int
	connTime      string
	reqIDSeq      int
	reqIDMu       sync.Mutex
	nextOrderID   int
	// orderIDFloor is the highest order ID a staged order of an earlier
	// session may still hold in TWS; no ID at or under it is handed out.
	orderIDFloor       int
	haveNextValidID    bool
	brokerIDExhausted  bool
	reservedOrderIDs   map[int]struct{}
	reservedRequestIDs map[int]struct{}
	// reportedOwnOrderIDs maps the order IDs the broker reported on this
	// socket generation as open orders of this client ID to what it reported
	// with them: an order an earlier session or process placed may be
	// claimed below the frontier to change it. Guarded by reqIDMu, cleared
	// with the epoch.
	reportedOwnOrderIDs map[int]ReportedOwnOrder
	// reportedOrderPermIDs retains non-authorizing identity constraints from
	// this client's status and open-order callbacks. Zero means conflicting
	// positive permanent IDs were observed in this socket epoch.
	reportedOrderPermIDs    map[int]int
	modifyPreviewIDs        map[int]bool
	modifyStatusUncertain   map[int]uint64
	modifyLocalIdentity     map[int]OrderChangeIdentity
	modifyStatusSerial      uint64
	modifyPreviewGeneration uint64
	brokerSessionEpoch      atomic.Uint64
	// inboundEpochMu keeps late receipts attributable after outbound invalidation.
	inboundEpochMu sync.RWMutex
	// account holds the raw msgManagedAccts value, which is a
	// comma-separated list for a login that carries several accounts.
	// managedAccounts is that value split into concrete codes. Guarded by
	// accountMu.
	account         string
	managedAccounts []string
	handshakeMu     sync.RWMutex
	handshakeReady  chan struct{}
	useTLS          bool

	// Outbound sequencing to guarantee single-writer semantics per client ID
	transportMu     sync.Mutex
	transportCond   *sync.Cond
	transportPaused bool
	// outboundSessionState is revoked at disconnect while brokerSessionEpoch and
	// the inbound epoch remain available to attribute late decoded receipts.
	outboundSessionState atomic.Uint64
	// evidenceBarrier is installed by Connector and shared with receipt publication.
	evidenceBarrier *sync.RWMutex

	packetLogger       PacketLogger
	packetLoggerMu     sync.RWMutex
	packetLoggerCloser func() error

	wireTap *WireInterceptor

	// Order tracking (scaffold for tests and local state)
	ordersMu    sync.RWMutex
	openOrders  map[int]*IBKROrder
	orderStatus map[int]string

	// Request aliasing (reqID -> metadata) for logging/system notices
	aliasMu  sync.RWMutex
	reqAlias map[int]reqAliasEntry

	logWireHex bool

	// Ensure write path runs serially
	writeMu         sync.Mutex
	writeInProgress atomic.Bool
	// publicationBarrier keeps protected sends inside one account publication.
	publicationBarrier *sync.RWMutex

	// Guard against repeated suspicious logs per symbol/payload.
	suspectMu        sync.Mutex
	suspectFlags     map[string]struct{}
	suspectSummaries map[string]string
	contractTimingMu sync.Mutex
	contractTimings  map[string]time.Duration

	// Read loop coordination so outbound requests wait until reader is ready
	readStartMu sync.Mutex
	readStartCh chan struct{}

	// Callbacks for status changes
	onConnect    func()
	onDisconnect func(error)

	// Message handling
	msgHandlers         map[int][]handlerEntry
	handlersMu          sync.RWMutex
	handlerSeq          uint64
	whatIfOrdersMu      sync.Mutex
	whatIfOrderIDs      map[int]struct{}
	openOrderObserverMu sync.RWMutex
	openOrderObserver   func(msgID int, fields []string, epoch uint64)
	orderStatusObserver func(fields []string, epoch uint64, disposition previewStatusDisposition)
	// inboundTaps counts the armed frame taps (handlers under
	// msgInboundTap); the reader skips the tap dispatch while it is zero.
	inboundTaps atomic.Int32

	// Market data type per reqID (1=RealTime,2=Frozen,3=Delayed,4=DelayedFrozen)
	mktDataType   map[int]int
	mktDataTypeMu sync.RWMutex

	optionContractMu     sync.RWMutex
	optionContractCache  map[string]ContractDetailsLite
	optionChainPrewarmed map[string]struct{}

	systemNoticeMu      sync.RWMutex
	systemNoticeHandler func(note *systemNotification, alias reqAliasEntry, epoch uint64) func()
	errorPostActionMu   sync.RWMutex
	errorPostAction     func(fields []string, epoch uint64) func()
	// noticeLog is installed by the owning Connector so wire-notice severity
	// can reflect state the connector already accounts for; see noticeLogContext.
	noticeLogMu sync.RWMutex
	noticeLog   noticeLogContext
	// suppressedCancelEchoes counts code-300 cancel echoes kept at debug while
	// the backend link was broken; the Connector reports the count once when
	// the link restores.
	suppressedCancelEchoes atomic.Uint64
	// suppressedDefinitionMisses counts code-200 notices kept at debug while
	// the backend link was broken, reported on the same restore bookend.
	suppressedDefinitionMisses atomic.Uint64

	// Competing live session detection (error 10197)
	competingMu          sync.RWMutex
	competingLiveSession bool

	// Portfolio data storage
	positions   map[string]*RawPosition
	positionsMu sync.RWMutex
	// portfolioStaging is the current reqAccountUpdates initial generation.
	// Published positions remain visible only with incomplete health until the
	// matching accountDownloadEnd atomically replaces them, and only once the
	// generation accounts for the stream's gross position value.
	portfolioStaging       map[string]*RawPosition
	portfolioStagingActive bool
	portfolioWire          portfolioWireTally
	// positionsSnapshot is isolated reqPositions state. It must never mutate
	// the streaming projection or its health while a one-shot fill is partial.
	positionsSnapshot       map[string]*RawPosition
	positionsSnapshotResult map[string]*RawPosition
	positionsSnapshotActive bool
	// portfolioProjectionMu makes cached rows and their receipt health atomic.
	portfolioProjectionMu sync.RWMutex
	portfolioHealthMu     sync.RWMutex
	portfolioHealth       PortfolioStreamHealth
	accountSummary        map[string]string
	// summarySnapshots accumulates account-summary rows per reqID so a
	// synchronous reqAccountSummary read cannot be clobbered by the
	// streaming reqAccountUpdates subscription, which writes the shared
	// accountSummary map (issue #12). Guarded by accountMu.
	summarySnapshots      map[int]*summarySnapshot
	summarySchedule       accountSummarySchedule
	retiredSummaryProbes  map[int]uint64
	currencyProbes        map[int]*currencyProbeSnapshot
	retiredCurrencyProbes map[int]uint64
	accountMu             sync.RWMutex
	accountStreamReceipt  accountStreamReceipt

	// Completion signals for async operations
	positionsEndChan   chan struct{} // Signals when position sync is complete
	acctSummaryEndChan chan struct{} // Signals when account summary is complete

	// Rate limiting
	rateLimiter *RateLimiter
	ctx         context.Context
	cancel      context.CancelFunc

	// Tracks which reqIDs currently hold a market data slot. The error
	// handler and CancelMarketData can both fire for the same reqID — without
	// this bookkeeping a single subscription would over-release the slot
	// semaphore on cleanup. Keyed by reqID; presence == slot held.
	marketDataSlotsMu sync.Mutex
	marketDataSlots   map[int]marketDataSlot
	// marketDataAdmission closes when the outbound session it was made for is
	// revoked; guarded by marketDataSlotsMu (see marketDataAdmissionEnded).
	marketDataAdmission chan struct{}
	// cancelRetryWait overrides the first retry wait of an owed cancel; zero
	// means marketDataCancelRetry. Tests shorten it.
	cancelRetryWait    time.Duration
	marketDataCensusAt time.Time

	// Start API failure tracking for adaptive backoff
	startAPIMu          sync.Mutex
	startAPIFailures    int
	lastStartAPIFailure time.Time
	// sessionStartErr and sessionStartRead are the latest attempt's failed
	// START_API and the messages the Gateway sent before it failed.
	sessionStartErr  error
	sessionStartRead int
	// startupReadBudget overrides defaultStartupReadBudget; tests shorten it.
	startupReadBudget time.Duration
	// accountsEpoch is the broker session epoch whose managedAccounts
	// message has been processed.
	accountsEpoch atomic.Uint64

	// errorMessageAfterInitialEpochCheck is a deterministic receipt-race test seam.
	errorMessageAfterInitialEpochCheck func()
	// systemNoticeAfterInitialEpochCheck is the msg-204 equivalent; production leaves it nil.
	systemNoticeAfterInitialEpochCheck func()
	// messageAfterInitialEpochCheck covers ordinary authority frames.
	messageAfterInitialEpochCheck func(msgID int)
}

type handlerEntry struct {
	id        uint64
	fn        func([]string)
	fnAtEpoch func([]string, uint64)
}

// PortfolioStreamHealth is receipt metadata for the streaming
// reqAccountUpdates portfolio cache. It contains no positions or balances;
// callers use it only to decide whether a cached projection is current enough
// to support a trustworthy negative rather than an unprimed or silent stream.
type PortfolioStreamHealth struct {
	Account            string
	RequestedAt        time.Time
	InitialCompletedAt time.Time
	LastUpdateAt       time.Time
	// ProjectionGeneration advances only when the structural portfolio
	// authority changes: scope/completeness/invalidity, contract set, or held
	// quantity. Mark-to-market and PnL-only ticks deliberately do not advance it.
	ProjectionGeneration uint64
	// ScopeConflictAt is set when the stream emits a portfolio or completion
	// frame for a blank or foreign account. Rows are retained as context, but
	// no receipt is trustworthy until reqAccountUpdates is resubscribed.
	ScopeConflictAt time.Time
	// InvalidPayloadAt is set when a portfolio generation contains a malformed
	// required identity, quantity, or valuation field. The entire staged
	// generation is discarded; later completion/heartbeat frames cannot bless
	// a partial projection.
	InvalidPayloadAt time.Time
	// DownloadShortAt is set when accountDownloadEnd closed a generation whose
	// rows leave more than portfolioFootingTolerance of the stream's own
	// GrossPositionValue unaccounted for. TWS answering a subscription shortly
	// after its own login sends such a generation with a genuine end marker.
	// The rows stay staged and unpublished and InitialCompletedAt stays zero
	// until late rows make the generation foot or a resubscribe replaces it.
	DownloadShortAt time.Time
}

// portfolioWireTally counts account-updates frames for the held-book warning
// (see portfolioHeldEpisode). It carries no account data.
type portfolioWireTally struct {
	rowsAccepted atomic.Uint64
	rowsDropped  atomic.Uint64
	endMarkers   atomic.Uint64
}

type portfolioWireCounts struct {
	rowsAccepted, rowsDropped, endMarkers uint64
}

func (c *Connection) portfolioWireCounts() portfolioWireCounts {
	return portfolioWireCounts{
		rowsAccepted: c.portfolioWire.rowsAccepted.Load(),
		rowsDropped:  c.portfolioWire.rowsDropped.Load(),
		endMarkers:   c.portfolioWire.endMarkers.Load(),
	}
}

// since returns the frames counted after start.
func (w portfolioWireCounts) since(start portfolioWireCounts) portfolioWireCounts {
	return portfolioWireCounts{
		rowsAccepted: w.rowsAccepted - start.rowsAccepted,
		rowsDropped:  w.rowsDropped - start.rowsDropped,
		endMarkers:   w.endMarkers - start.endMarkers,
	}
}

// portfolioFootingTolerance is the share of the stream's GrossPositionValue a
// completed download may leave unaccounted for. A complete book foots to
// within rounding; a generation delivered while TWS was still loading the
// account covered about a third of it.
const portfolioFootingTolerance = 0.05

// portfolioGrossCoverage returns the share of the account-updates stream's
// GrossPositionValue that rows account for: the sum of absolute market values,
// each converted to the account base. ok is false when the stream carries no
// positive gross position value or a row's currency has no exchange rate; the
// end marker then stands alone.
func portfolioGrossCoverage(rows map[string]*RawPosition, accountValues map[string]string, fxRate func(base, currency string) (float64, bool)) (coverage float64, ok bool) {
	summary := parseAccountSummary(accountValues, "")
	if summary.GrossPositionValue == nil || !finiteFloat(*summary.GrossPositionValue) || *summary.GrossPositionValue <= 0 {
		return 0, false
	}
	base := strings.ToUpper(strings.TrimSpace(summary.BaseCurrency))
	gross := 0.0
	for _, row := range rows {
		if row == nil || row.Position == 0 {
			continue
		}
		rate := 1.0
		if currency := strings.ToUpper(strings.TrimSpace(row.Contract.Currency)); currency != base {
			var known bool
			if rate, known = portfolioRowRate(summary.CurrencyLedger[currency].ExchangeRate, base, currency, fxRate); !known {
				portfolioLogger.Warnf("Portfolio download has no exchange rate for %s; its completeness rests on the end marker alone", currency)
				return 0, false
			}
		}
		gross += math.Abs(row.MarketValue) * rate
	}
	return gross / *summary.GrossPositionValue, true
}

// portfolioRowRate prefers the stream's own rate. A 1 on a non-base currency is
// not one: TWS sends it for every currency on a live EUR-base account, and
// taking it overstates coverage by the difference, so a short download passes.
func portfolioRowRate(streamRate float64, base, currency string, fxRate func(base, currency string) (float64, bool)) (float64, bool) {
	if finiteFloat(streamRate) && streamRate > 0 && streamRate != 1 {
		return streamRate, true
	}
	if fxRate == nil || base == "" {
		return 0, false
	}
	rate, ok := fxRate(base, currency)
	return rate, ok && finiteFloat(rate) && rate > 0
}

// portfolioGenerationShort reports whether rows are provably short of the
// stream's gross position value, with the coverage for the log line.
func portfolioGenerationShort(rows map[string]*RawPosition, accountValues map[string]string, fxRate func(base, currency string) (float64, bool)) (float64, bool) {
	coverage, ok := portfolioGrossCoverage(rows, accountValues, fxRate)
	return coverage, ok && coverage < 1-portfolioFootingTolerance
}

type reqAliasEntry struct {
	symbol       string
	secType      string
	exchange     string
	primaryExch  string
	currency     string
	localSymbol  string
	tradingClass string
	// conID is the exact identity the request carried, zero for a
	// symbol-only lookup. A "no security definition" for a zero conID is a
	// discovery miss the requester classifies; for a known conID it is a
	// stale identity (the cached OKE conId of 2026-09-28) and stays loud.
	conID int
	// callerClassifiesMiss marks a request sent under
	// WithDefinitionMissClassified: its requester records a "no security
	// definition" answer itself, so the echo is INFO even for a known conID.
	callerClassifiesMiss bool
}

func (c *Connection) registerReqAlias(ctx context.Context, reqID int, contract Contract) {
	if reqID <= 0 || contract.Symbol == "" {
		return
	}
	entry := reqAliasEntry{
		callerClassifiesMiss: DefinitionMissClassified(ctx),
		conID:                contract.ConID,
		symbol:               strings.ToUpper(contract.Symbol),
		secType:              strings.ToUpper(contract.SecType),
		exchange:             strings.ToUpper(contract.Exchange),
		primaryExch:          strings.ToUpper(contract.PrimaryExch),
		currency:             strings.ToUpper(contract.Currency),
		localSymbol:          contract.LocalSymbol,
		tradingClass:         contract.TradingClass,
	}
	c.aliasMu.Lock()
	c.reqAlias[reqID] = entry
	c.aliasMu.Unlock()
}

func (c *Connection) lookupReqAlias(reqID int) (reqAliasEntry, bool) {
	if reqID <= 0 {
		return reqAliasEntry{}, false
	}
	c.aliasMu.RLock()
	alias, ok := c.reqAlias[reqID]
	c.aliasMu.RUnlock()
	return alias, ok
}

// SetSystemNoticeHandler is retained for v2 source compatibility. Its private
// parameter types mean callers outside this package can only clear the handler.
func (c *Connection) SetSystemNoticeHandler(handler func(note *systemNotification, alias reqAliasEntry)) {
	if handler == nil {
		c.SetSystemNoticeHandlerAtEpoch(nil)
		return
	}
	c.SetSystemNoticeHandlerAtEpoch(func(note *systemNotification, alias reqAliasEntry, _ uint64) {
		handler(note, alias)
	})
}

// SetSystemNoticeHandlerAtEpoch is retained for v2 source compatibility. Its
// private parameter types mean callers outside this package can only clear it.
func (c *Connection) SetSystemNoticeHandlerAtEpoch(handler func(note *systemNotification, alias reqAliasEntry, epoch uint64)) {
	if handler == nil {
		c.SetSystemNoticeHandlerAtEpochWithPostAction(nil)
		return
	}
	c.SetSystemNoticeHandlerAtEpochWithPostAction(func(note *systemNotification, alias reqAliasEntry, epoch uint64) func() {
		handler(note, alias, epoch)
		return nil
	})
}

// noticeLogContext lets the owning Connector shape the severity of wire
// notices it already accounts for elsewhere. Each probe is optional and runs
// on the read loop for every notice, so it must stay cheap and lock-light.
type noticeLogContext struct {
	// backendLinkDown reports an announced TWS-to-IBKR link break (1100 or
	// 2110, until the 1101/1102 restore). Requests sent into a dead link are
	// never registered by the backend, so their teardown cancels draw code
	// 300 ("Can't find EId") for every leg: a consequence of the outage the
	// connector already warned about once, not a verdict, so those echoes stay
	// in debug logs while the break holds (1,681 WARN lines in 80 minutes on
	// 2026-10-02).
	backendLinkDown func() bool
	// backendLinkUnsettled reports a broken link or one restored less than
	// BackendRestoreSettle ago. TWS answers the requests a loss cut with code
	// 200 "no security definition" for every contract (IND, FUT and BILL
	// lookups included), during the break and in the burst it flushes after
	// the restore, so those misses are the outage's echo, not a verdict.
	backendLinkUnsettled func() bool
	// knownEntitlementGap reports whether a 354 repeats an entitlement gap the
	// connector already warned about for this request's subscription key.
	knownEntitlementGap func(reqID int, alias reqAliasEntry) bool
}

func (c *Connection) setNoticeLogContext(ctx noticeLogContext) {
	c.noticeLogMu.Lock()
	c.noticeLog = ctx
	c.noticeLogMu.Unlock()
}

func (c *Connection) noticeLogContextSnapshot() noticeLogContext {
	c.noticeLogMu.RLock()
	defer c.noticeLogMu.RUnlock()
	return c.noticeLog
}

// takeSuppressedCancelEchoes returns and resets the count of cancel echoes
// kept at debug during a backend-link break.
func (c *Connection) takeSuppressedCancelEchoes() uint64 {
	return c.suppressedCancelEchoes.Swap(0)
}

// takeSuppressedDefinitionMisses returns and resets the count of code-200
// notices kept at debug during a backend-link break.
func (c *Connection) takeSuppressedDefinitionMisses() uint64 {
	return c.suppressedDefinitionMisses.Swap(0)
}

// SetSystemNoticeHandlerAtEpochWithPostAction installs the Connector-owned
// callback. Its action runs after the inbound lock is released, avoiding a
// reconnect deadlock. External callers can only pass nil because its parameter
// types are private; the export remains for v2 source compatibility.
func (c *Connection) SetSystemNoticeHandlerAtEpochWithPostAction(handler func(note *systemNotification, alias reqAliasEntry, epoch uint64) func()) {
	c.systemNoticeMu.Lock()
	c.systemNoticeHandler = handler
	c.systemNoticeMu.Unlock()
}

func (c *Connection) dispatchSystemNotice(note *systemNotification, alias reqAliasEntry, epochs ...uint64) func() {
	epoch := c.BrokerSessionEpoch()
	if len(epochs) > 0 {
		epoch = epochs[0]
	}
	c.systemNoticeMu.RLock()
	handler := c.systemNoticeHandler
	c.systemNoticeMu.RUnlock()
	if handler != nil {
		return handler(note, alias, epoch)
	}
	return nil
}

// setErrorPostActionHandler installs the Connector-owned msgErr handler whose
// returned action may perform outbound recovery only after the inbound socket-
// generation lease has been released. Connector installs it before Connect.
func (c *Connection) setErrorPostActionHandler(handler func(fields []string, epoch uint64) func()) {
	c.errorPostActionMu.Lock()
	c.errorPostAction = handler
	c.errorPostActionMu.Unlock()
}

func (c *Connection) dispatchErrorPostAction(fields []string, epoch uint64) func() {
	c.errorPostActionMu.RLock()
	handler := c.errorPostAction
	c.errorPostActionMu.RUnlock()
	if handler == nil {
		return nil
	}
	return handler(fields, epoch)
}

func (c *Connection) resetReadStartCh() {
	c.readStartMu.Lock()
	c.readStartCh = make(chan struct{})
	c.readStartMu.Unlock()
}

func (c *Connection) signalReadStarted() {
	c.readStartMu.Lock()
	ch := c.readStartCh
	c.readStartMu.Unlock()
	if ch != nil {
		select {
		case <-ch:
			// already closed
		default:
			close(ch)
		}
	}
}

func (c *Connection) waitForReadStart(timeout time.Duration) {
	c.readStartMu.Lock()
	ch := c.readStartCh
	c.readStartMu.Unlock()
	if ch == nil {
		return
	}
	if timeout <= 0 {
		<-ch
		return
	}
	select {
	case <-ch:
	case <-time.After(timeout):
		connectLogger.Warnf("Client %d: read loop start wait timed out after %s", c.config.ClientID, timeout)
	}
}

// NewConnection constructs a disconnected session; nil uses [DefaultConfig].
func NewConnection(config *ConnectionConfig) *Connection {
	if config == nil {
		config = DefaultConfig()
	} else {
		configCopy := *config
		config = &configCopy

		// Fill in missing timeouts/intervals with safe defaults to avoid zero-value panics
		def := DefaultConfig()
		if config.ConnectTimeout == 0 {
			config.ConnectTimeout = def.ConnectTimeout
		}
		if config.HeartbeatInterval == 0 {
			config.HeartbeatInterval = def.HeartbeatInterval
		}
		if config.MaxClientIDRetries == 0 {
			config.MaxClientIDRetries = def.MaxClientIDRetries
		}
		if config.MaxRetries == 0 {
			config.MaxRetries = def.MaxRetries
		}
		if config.InitialDelay == 0 {
			config.InitialDelay = def.InitialDelay
		}
		if config.MaxDelay == 0 {
			config.MaxDelay = def.MaxDelay
		}
		if config.BackoffMultiplier == 0 {
			config.BackoffMultiplier = def.BackoffMultiplier
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	conn := &Connection{
		config:               config,
		status:               StatusDisconnected,
		reconnectChan:        make(chan struct{}, 1),
		failedWrites:         make(chan failedWriteReport, 1),
		stopChan:             make(chan struct{}),
		msgHandlers:          make(map[int][]handlerEntry),
		mktDataType:          make(map[int]int),
		positions:            make(map[string]*RawPosition),
		accountSummary:       make(map[string]string),
		summarySnapshots:     make(map[int]*summarySnapshot),
		reqIDSeq:             1,
		reservedOrderIDs:     make(map[int]struct{}),
		reservedRequestIDs:   make(map[int]struct{}),
		reportedOwnOrderIDs:  make(map[int]ReportedOwnOrder),
		openOrders:           make(map[int]*IBKROrder),
		orderStatus:          make(map[int]string),
		reqAlias:             make(map[int]reqAliasEntry),
		logWireHex:           config.LogWireHex,
		suspectFlags:         make(map[string]struct{}),
		suspectSummaries:     make(map[string]string),
		contractTimings:      make(map[string]time.Duration),
		optionContractCache:  make(map[string]ContractDetailsLite),
		optionChainPrewarmed: make(map[string]struct{}),
		readStartCh:          make(chan struct{}),
		ctx:                  ctx,
		cancel:               cancel,
		rateLimiter:          NewRateLimiter(ctx),
		marketDataSlots:      make(map[int]marketDataSlot),
		positionsEndChan:     make(chan struct{}, 1),
		acctSummaryEndChan:   make(chan struct{}, 1),
		serverVersion:        0,
		useTLS:               config.UseTLS,
	}

	// Use shared wire interceptor if provided, otherwise create per-connection (legacy)
	if config.WireInterceptor != nil {
		conn.wireTap = config.WireInterceptor
	} else if interceptor, err := NewWireInterceptorFromEnv(config.ClientID); err != nil {
		wireLogger.Warnf("Client %d: failed to initialize wire interceptor: %v", config.ClientID, err)
		ibkrLogger.Warnf("[WIRE] Client %d: failed to initialize wire interceptor: %v", config.ClientID, err)
	} else {
		conn.wireTap = interceptor
	}

	conn.transportCond = sync.NewCond(&conn.transportMu)
	conn.resetHandshakeReady()

	if config.PacketLogPath != "" {
		path := config.PacketLogPath
		if strings.Contains(path, "%d") {
			path = fmt.Sprintf(path, config.ClientID)
		}
		if logger, err := NewHexPacketLogger(path); err != nil {
			ibkrLogger.Warnf("Client %d: failed to initialize packet logger: %v", config.ClientID, err)
		} else {
			conn.SetPacketLogger(logger)
			config.PacketLogPath = path
		}
	}

	return conn
}

// rejectedBeforeHandshake wraps err with ErrRejectedBeforeHandshake when it
// is the peer ending the connection — a reset, a broken pipe, or an EOF in
// place of the first byte — and returns every other error unchanged.
func rejectedBeforeHandshake(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ErrRejectedBeforeHandshake, err)
	}
	return err
}

func (c *Connection) dialEndpoint(ctx context.Context, useTLS bool) (net.Conn, error) {
	addr := fmt.Sprintf("%s:%d", c.config.Host, c.config.Port)
	dialer := net.Dialer{Timeout: c.config.ConnectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		// A reset here means the kernel completed the TCP handshake and the
		// peer tore the connection down before the dialer looked at it.
		return nil, fmt.Errorf("failed to connect to IBKR at %s: %w", addr, rejectedBeforeHandshake(err))
	}

	// Disable Nagle's algorithm so buffered protocol frames transmit immediately.
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		if err := tcpConn.SetNoDelay(true); err != nil {
			conn.Close()
			// The only way this option fails on a socket the dial just
			// returned is the peer having reset it in between: Darwin
			// answers EINVAL once both directions are shut down.
			return nil, fmt.Errorf("failed to set TCP_NODELAY: %w: %w", ErrRejectedBeforeHandshake, err)
		}
	}

	if !useTLS {
		return conn, nil
	}
	tlsCfg := &tls.Config{
		InsecureSkipVerify: c.config.TLSInsecureSkipVerify,
	}
	serverName := c.config.TLSServerName
	if serverName == "" && !c.config.TLSInsecureSkipVerify {
		serverName = c.config.Host
	}
	if serverName != "" {
		tlsCfg.ServerName = serverName
	}
	tlsConn := tls.Client(conn, tlsCfg)
	// HandshakeContext bounds a server that accepts TCP but never completes TLS.
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("tls handshake failed: %w", rejectedBeforeHandshake(err))
	}
	return tlsConn, nil
}

// attachSocket makes netConn the transport of the session being opened.
func (c *Connection) attachSocket(netConn net.Conn) {
	c.conn = netConn
	c.reader = bufio.NewReader(netConn)
	c.writer = bufio.NewWriter(netConn)

	c.scanner = bufio.NewScanner(netConn)
	c.scanner.Split(c.scanMessages)
	c.scanner.Buffer(make([]byte, 4096), 1024*1024) // 1MB max message
}

// closeConnection drops transport fields after the reader goroutine has exited.
func (c *Connection) closeConnection() {
	c.closeSocket()
	c.conn = nil
	c.reader = nil
	c.writer = nil
	c.scanner = nil
}

// closeSocket unblocks a reader without clearing fields it may still access.
// socketWriteTimeout bounds any single TCP write/flush so a wedged gateway
// socket cannot hold transportMu or deadlock Disconnect indefinitely.
const socketWriteTimeout = 10 * time.Second

func (c *Connection) setSocketWriteDeadline(d time.Time) {
	if c.conn != nil {
		_ = c.conn.SetWriteDeadline(d)
	}
}

// writeFailure is a socket a write or flush to it failed on, and why.
type writeFailure struct {
	conn net.Conn
	err  error
}

// failedWrite records a failed write. Call it under the transport lock,
// where c.conn is the socket written to.
func (c *Connection) failedWrite(err error) *writeFailure {
	return &writeFailure{conn: c.conn, err: err}
}

// failedWriteReport is a failed write and the session generation it wrote in.
type failedWriteReport struct {
	admitted uint64
	failure  *writeFailure
}

// endSessionAfterFailedWrite hands a failed write to the session's own
// goroutine, heartbeatMonitor, which ends the session. The sender learns of
// its failure at once and runs no loss handler: it may hold locks they take,
// and the send path stays clear of the daemon's callbacks. One report is
// enough; a full channel already holds one.
func (c *Connection) endSessionAfterFailedWrite(admitted uint64, failed *writeFailure) {
	if failed == nil {
		return
	}
	select {
	case c.failedWrites <- failedWriteReport{admitted: admitted, failure: failed}:
	default:
	}
}

// endSessionOnFailedWrite ends the session whose socket refused a write.
// The buffered writer keeps that error, so the session can never send again,
// and a Gateway that stopped reading still streams ticks, so the heartbeat
// stays fresh: without this the daemon kept a session that could only fail.
// It runs on heartbeatMonitor, so never under the transport lock
// (handleDisconnection takes it), and only for the generation that wrote, so a late error from a retired
// socket cannot end its successor. The socket is closed after the loss is
// recorded, which ends its reader; a reconnect has its own socket by then.
// It reports whether it ended the session.
func (c *Connection) endSessionOnFailedWrite(admitted uint64, failed *writeFailure) bool {
	if failed == nil || failed.conn == nil || c.outboundSessionState.Load()>>1 != admitted>>1 {
		return false
	}
	ended := false
	if c.Status() == StatusConnected {
		c.logOwnedWarn(connectLogger, "Send to the Gateway failed, ending the session (Client ID: %d): %v", c.config.ClientID, failed.err)
		c.handleDisconnection(fmt.Errorf("send to the Gateway failed: %w", failed.err))
		ended = true
	}
	_ = failed.conn.Close()
	return ended
}

func (c *Connection) closeSocket() {
	if c.conn != nil {
		_ = c.conn.SetWriteDeadline(time.Now())
		_ = c.conn.Close()
	}
}

// SetPacketLogger installs a packet logger invoked for every outbound frame.
// Passing nil disables logging. Frames may contain account IDs, order
// references, and order details; callers must protect the sink as sensitive
// data and use it only for short-lived debugging.
func (c *Connection) SetPacketLogger(logger PacketLogger) {
	c.packetLoggerMu.Lock()
	if c.packetLoggerCloser != nil {
		if err := c.packetLoggerCloser(); err != nil {
			ibkrLogger.Warnf("packet logger close error: %v", err)
		}
		c.packetLoggerCloser = nil
	}
	c.packetLogger = logger
	if logger != nil {
		if closer, ok := logger.(interface{ Close() error }); ok {
			c.packetLoggerCloser = closer.Close
		}
	}
	c.packetLoggerMu.Unlock()
}

// logConnectAttempt leaves the daemon responsible for bounded outage warnings.
func (c *Connection) logConnectAttempt(format string, args ...any) {
	c.logOwnedWarn(connectLogger, format, args...)
}

// logOwnedWarn logs a failed connection attempt or a lost session. On a
// managed connection the owner reports the outage once, so the line is a
// debug diagnostic; standalone callers keep the warning.
func (c *Connection) logOwnedWarn(l logging.Entry, format string, args ...any) {
	if c.config.ManagedConnectionLogging {
		l.Debugf(format, args...)
		return
	}
	l.Warnf(format, args...)
}

// logReadFailure logs a read error that ends the stream. A transport loss on
// a managed connection is its owner's outage and logs at debug. Any other
// read error keeps its level, error when fault is set: an oversized frame is
// a protocol fault no outage explains, and a timeout inside a frame leaves
// the stream misaligned.
func (c *Connection) logReadFailure(l logging.Entry, fault bool, err error, format string, args ...any) {
	switch {
	case c.config.ManagedConnectionLogging && transportLoss(err):
		l.Debugf(format, args...)
	case fault:
		l.Errorf(format, args...)
	default:
		l.Warnf(format, args...)
	}
}

// transportLoss reports whether err is the peer or the network ending the
// socket (EOF, reset, broken pipe) rather than a protocol fault or a read
// timeout. crypto/tls reports a TLS alert as a *net.OpError with Op "remote
// error" or "local error"; that is a protocol fault on a live socket.
func transportLoss(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return !opErr.Timeout() && opErr.Op != "remote error" && opErr.Op != "local error"
	}
	return false
}

func (c *Connection) ensurePacketLogger() {
	if c.config == nil || c.config.PacketLogPath == "" {
		return
	}
	c.packetLoggerMu.RLock()
	loggerPresent := c.packetLogger != nil
	c.packetLoggerMu.RUnlock()
	if loggerPresent {
		return
	}
	logger, err := NewHexPacketLogger(c.config.PacketLogPath)
	if err != nil {
		ibkrLogger.Warnf("Client %d: unable to open packet logger: %v", c.config.ClientID, err)
		return
	}
	c.SetPacketLogger(logger)
}

// isClientIDInUseError reports whether err wraps the client-ID collision sentinel.
func isClientIDInUseError(err error) bool {
	return errors.Is(err, errClientIDInUse)
}

// Connect establishes and handshakes the configured TWS or Gateway session.
func (c *Connection) Connect(ctx context.Context) error {
	clientID := c.config.ClientID

	// Limit to 5 retries max. Retries are for transient startAPI/handshake
	// failures on the same configured ID; a 326 collision is terminal because
	// neighboring IDs are reserved for other ibkr lanes.
	maxRetries := max(min(c.config.MaxClientIDRetries, 5), 1)

	// Attempt narration stays at debug so an unavailable gateway does not flood logs.
	connectLogger.Debugf("Starting connection process with Client ID %d, MaxRetries=%d",
		clientID, maxRetries)

	for attempt := range maxRetries {
		c.config.ClientID = clientID
		connectLogger.Debugf("Attempting connection with Client ID %d (attempt %d/%d)",
			clientID, attempt+1, maxRetries)

		err := c.connectWithClientID(ctx)
		if err == nil {
			return nil
		}

		if errors.Is(err, errClientIDInUse) {
			connectLogger.Errorf("Client ID %d already in use; not auto-walking to another reserved client ID", clientID)
			return err
		}

		if errors.Is(err, errStartAPIFailed) {
			c.logConnectAttempt("startAPI failed for Client ID %d; retrying", clientID)
			continue
		}

		// Non-client ID error (dial refused / TLS handshake / net error) —
		// return immediately. Logs at Debug, not Error: the daemon owns the
		// deduped connect verdict (see the connect-narration note above and
		// server.connectWithFailover), so at Error this single line floods
		// ibkr-daemon.log on every demand-driven reconnect cycle while the
		// gateway is down — 66,900 identical "connection refused" lines over a
		// 7h outage, observed 2026-07-08. The real 326 collision above stays at
		// Error; the daemon paces the retries themselves via reconnectBackoff.
		connectLogger.Debugf("Connection failed with non-client ID error: %v", err)
		return err
	}

	return fmt.Errorf("failed to connect after %d attempts with client ID %d", maxRetries, clientID)
}

// connectWithClientID attempts connection with specific client ID
func (c *Connection) connectWithClientID(ctx context.Context) error {
	c.setStatus(StatusConnecting)
	c.ensurePacketLogger()

	attempts := c.tlsAttempts()
	var lastErr error

	for idx, useTLS := range attempts {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if idx > 0 {
			c.logConnectAttempt("Client %d: retrying with tls=%v after error: %v", c.config.ClientID, useTLS, lastErr)
		}

		outboundEpoch := c.beginOutboundSession()
		c.resetHandshakeReady()
		c.resetOrderIDReadiness()

		if err := c.connectAttempt(ctx, useTLS, outboundEpoch); err != nil {
			lastErr = err
			c.closeConnection()
			c.resumeTransport()
			if ctx != nil {
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
			}
			if errors.Is(err, errHandshakeNoData) && idx+1 < len(attempts) {
				c.logConnectAttempt("Client %d: handshake returned no data (tls=%v); attempting fallback", c.config.ClientID, useTLS)
				continue
			}
			return err
		}

		return nil
	}

	if lastErr != nil {
		return lastErr
	}

	return fmt.Errorf("failed to connect to IBKR (client %d)", c.config.ClientID)
}

func (c *Connection) connectAttempt(ctx context.Context, useTLS bool, outboundEpoch uint64) error {
	addr := fmt.Sprintf("%s:%d", c.config.Host, c.config.Port)
	connectLogger.Debugf("Client %d: Connecting to %s (tls=%v)...", c.config.ClientID, addr, useTLS)

	netConn, err := c.dialEndpoint(ctx, useTLS)
	if err != nil {
		c.setStatus(StatusDisconnected)
		c.sessionNotStarted(0, nil) // this attempt never reached START_API
		return err
	}

	// The context bounds the handshake, not the session it opens: a cancel
	// closes the socket only until the session has started, where stop takes
	// the socket from it for good. Callers cancel the context the moment
	// Connect returns. Until 2026-12-19 a watcher goroutine that had not yet
	// reached its select by then saw both its stop signal and the cancel
	// ready, and half the time closed the new session's socket.
	var cancelOnce sync.Once
	stop := func() bool { return true }
	if ctx != nil {
		if cerr := ctx.Err(); cerr != nil {
			_ = netConn.Close()
			return cerr
		}
		stop = context.AfterFunc(ctx, func() { cancelOnce.Do(func() { _ = netConn.Close() }) })
		defer stop()
	}

	c.attachSocket(netConn)

	connectLogger.Infof("Client %d: Starting handshake...", c.config.ClientID)
	if err := c.handshake(); err != nil {
		if c.config.ManagedConnectionLogging {
			connectLogger.Debugf("Client %d: Handshake failed: %v", c.config.ClientID, err)
		} else {
			connectLogger.Errorf("Client %d: Handshake failed: %v", c.config.ClientID, err)
		}
		c.setStatus(StatusDisconnected)
		c.sessionNotStarted(0, nil) // this attempt never reached START_API
		cancelOnce.Do(func() { _ = netConn.Close() })
		return fmt.Errorf("handshake failed: %w", err)
	}
	connectLogger.Infof("Client %d: Handshake successful (serverVersion=%d)", c.config.ClientID, c.serverVersion)

	connectLogger.Infof("Client %d: Starting API...", c.config.ClientID)
	if err := c.startAPI(); err != nil {
		if !errors.Is(err, errNoNextValidID) {
			c.sessionNotStarted(0, nil) // the latest attempt failed otherwise
		}
		if isClientIDInUseError(err) {
			connectLogger.Warnf("Client %d: startAPI rejected client ID in use: %v", c.config.ClientID, err)
			c.setStatus(StatusDisconnected)
			return err
		}
		delay := c.registerStartAPIFailure()
		c.logConnectAttempt("Client %d: Failed to start API: %v (backing off %s)", c.config.ClientID, err, delay)
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return fmt.Errorf("%w: context cancelled during startAPI backoff: %w", errStartAPIFailed, ctx.Err())
			}
		}
		return fmt.Errorf("%w: %v", errStartAPIFailed, err)
	}
	connectLogger.Infof("Client %d: API started successfully", c.config.ClientID)
	c.resetStartAPIFailure()
	// The session has started, and the context lets go of the socket before
	// the session is published. A cancel that has already fired closed the
	// socket, so the attempt fails with it rather than return a dead session.
	if !stop() {
		c.setStatus(StatusDisconnected)
		return ctx.Err()
	}
	c.lastHeartbeatNano.Store(time.Now().UnixNano())
	c.statusMu.Lock()
	c.status = StatusConnected
	c.connectedAt = time.Now()
	c.errorCount = 0
	c.lastError = nil
	c.statusMu.Unlock()
	if !c.activateOutboundSession(outboundEpoch) {
		c.setStatus(StatusDisconnected)
		return fmt.Errorf("connection invalidated before outbound session publication")
	}

	c.useTLS = useTLS

	connectLogger.Infof("Connection established (Client ID: %d, Server Version: %d, tls=%v)", c.config.ClientID, c.serverVersion, c.useTLS)

	c.resetReadStartCh()
	c.wg.Add(2)
	go c.heartbeatMonitor()
	go c.readMessages()
	c.waitForReadStart(500 * time.Millisecond)
	c.signalHandshakeReady()

	if c.onConnect != nil {
		c.onConnect()
	}

	return nil
}

// Disconnect closes the protocol session and stops its background work.
func (c *Connection) Disconnect() error {
	// Revoke outbound authority atomically and close the socket first so any
	// goroutine blocked inside a TCP Write/Flush under transportMu wakes
	// immediately instead of deadlocking invalidateOutboundSession or
	// rateLimiter.Stop.
	c.publishRevokedOutboundSession()
	c.statusMu.Lock()
	wasConnected := c.status == StatusConnected
	c.status = StatusDisconnected
	c.statusMu.Unlock()

	// Signal shutdown first - this stops new requests from being queued
	c.stopOnce.Do(func() {
		close(c.stopChan)
	})

	// Cancel context and close the socket before waiting on transportMu or
	// rate-limiter workers so a wedged write cannot stall shutdown.
	if c.cancel != nil {
		c.cancel()
	}
	c.closeSocket()

	c.invalidateOutboundSession(false)

	// Stop the rate limiter - this drains the queue and waits for in-flight requests
	if c.rateLimiter != nil {
		c.rateLimiter.Stop()
	}

	// Do not flush: the buffer may hold a partial frame that IBKR would reject.

	// Bound the wait in case a platform socket close fails to unblock Read.
	waitDone := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		c.closeConnection()
	case <-time.After(2 * time.Second):
		// The parked reader may still dereference the transport fields, so
		// they stay in place; the next connectAttempt replaces them anyway.
		connectLogger.Warnf("Disconnect: goroutines still running after 2s; closing socket to unblock (Client ID: %d)", c.config.ClientID)
	}

	// Log only a real connected-to-disconnected transition at info.
	if wasConnected {
		connectLogger.Infof("Connection closed (Client ID: %d)", c.config.ClientID)
	} else {
		connectLogger.Debugf("Connection closed (Client ID: %d)", c.config.ClientID)
	}

	if wasConnected && c.onDisconnect != nil {
		c.onDisconnect(nil)
	}

	if c.wireTap != nil {
		_ = c.wireTap.Close()
	}

	c.SetPacketLogger(nil)

	return nil
}

// reconnectWithBackoff retries a lost session using configured exponential backoff.
func (c *Connection) reconnectWithBackoff(ctx context.Context) {
	defer c.wg.Done()

	attempt := 0

	for {
		select {
		case <-c.stopChan:
			return
		case <-c.reconnectChan:
			// Reset attempt counter on new reconnect request
			attempt = 0
		case <-time.After(c.calculateBackoff(attempt)):
			if attempt >= c.config.MaxRetries {
				c.setStatus(StatusFailed)
				connectLogger.Errorf("Reconnection failed after %d attempts", attempt)
				return
			}

			attempt++
			connectLogger.Warnf("Reconnection attempt %d/%d (Client ID: %d)",
				attempt, c.config.MaxRetries, c.config.ClientID)

			c.setStatus(StatusReconnecting)

			connectCtx, cancel := context.WithTimeout(ctx, c.config.ConnectTimeout)
			err := c.Connect(connectCtx)
			cancel()

			if err == nil {
				connectLogger.Infof("Reconnection successful (Client ID: %d)", c.config.ClientID)
				return
			}

			c.statusMu.Lock()
			c.errorCount++
			c.lastError = err
			c.statusMu.Unlock()
		}
	}
}

// calculateBackoff calculates delay with exponential backoff and optional jitter
func (c *Connection) calculateBackoff(attempt int) time.Duration {
	if attempt == 0 {
		return 0
	}

	// Calculate exponential backoff
	delay := float64(c.config.InitialDelay) * math.Pow(c.config.BackoffMultiplier, float64(attempt-1))

	// Cap at max delay
	if delay > float64(c.config.MaxDelay) {
		delay = float64(c.config.MaxDelay)
	}

	// Add jitter if enabled (±10% randomization)
	if c.config.Jitter {
		jitter := delay * 0.1 * (rand.Float64()*2 - 1)
		delay += jitter
	}

	return time.Duration(delay)
}

// heartbeatMonitor checks connection health periodically and ends a session
// a send could not write to (endSessionAfterFailedWrite).
func (c *Connection) heartbeatMonitor() {
	defer c.wg.Done()

	ticker := time.NewTicker(c.config.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.stopChan:
			return
		case r := <-c.failedWrites:
			if c.endSessionOnFailedWrite(r.admitted, r.failure) {
				return
			}
		case <-ticker.C:
			c.statusMu.RLock()
			status := c.status
			c.statusMu.RUnlock()
			lastHeartbeat := time.Unix(0, c.lastHeartbeatNano.Load())

			if status != StatusConnected {
				continue
			}

			// Liveness is an answer, never a send: the reader loop records
			// every frame this socket receives, the reply to the request
			// below included. A Gateway that accepts requests and answers
			// none therefore goes stale here within two intervals and is
			// redialled; counting a successful send as liveness had kept such
			// a session "connected" indefinitely.
			if silent := time.Since(lastHeartbeat); silent >= c.config.HeartbeatInterval*2 {
				c.logOwnedWarn(connectLogger, "Heartbeat timeout: the Gateway answered nothing for %s (Client ID: %d)", silent.Round(time.Second), c.config.ClientID)
				c.handleDisconnection(fmt.Errorf("heartbeat timeout: no answer for %s", silent.Round(time.Second)))
				return
			} else if silent < c.config.HeartbeatInterval/2 {
				// Recent inbound frames already proved the socket alive.
				continue
			}

			// Send heartbeat request to IBKR. A failed send is left to the
			// answer timeout above, which ends the session; on a managed
			// connection that loss is the owner's to report.
			if err := c.RequestCurrentTime(); err != nil {
				c.logOwnedWarn(connectLogger, "Failed to send heartbeat: %v", err)
			}
		}
	}
}

// handleDisconnection triggers reconnection if auto-reconnect is enabled
func (c *Connection) handleDisconnection(err error) {
	// Preserve brokerSessionEpoch for late inbound receipt attribution, but
	// revoke all outbound authority and unblock any wedged TCP write before
	// acquiring transportMu.
	c.publishRevokedOutboundSession()
	c.setSocketWriteDeadline(time.Now())
	c.invalidateOutboundSession(true)
	c.statusMu.Lock()
	if c.status != StatusConnected {
		c.statusMu.Unlock()
		return
	}
	c.status = StatusDisconnected
	c.lastError = err
	c.statusMu.Unlock()
	c.pauseTransport()

	c.logOwnedWarn(connectLogger, "Disconnection detected (Client ID: %d): %v", c.config.ClientID, err)

	if c.onDisconnect != nil {
		c.onDisconnect(err)
	}

	if c.config.AutoReconnect {
		select {
		case c.reconnectChan <- struct{}{}:
			c.wg.Add(1)
			go c.reconnectWithBackoff(context.Background())
		default:
			// Reconnection already in progress
		}
	}
}

// Status returns the current connection lifecycle state.
func (c *Connection) Status() ConnectionStatus {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.status
}

// IsConnected reports whether the protocol session is connected.
func (c *Connection) IsConnected() bool {
	return c.Status() == StatusConnected
}

// setStatus updates connection status safely
func (c *Connection) setStatus(status ConnectionStatus) {
	c.statusMu.Lock()
	c.status = status
	c.statusMu.Unlock()
}

// SetOnConnect replaces the callback invoked after a successful connection.
func (c *Connection) SetOnConnect(fn func()) {
	c.onConnect = fn
}

// SetOnDisconnect replaces the callback invoked after a connection is lost.
func (c *Connection) SetOnDisconnect(fn func(error)) {
	c.onDisconnect = fn
}

// GetConnectionInfo returns a detached snapshot of connection diagnostics.
func (c *Connection) GetConnectionInfo() map[string]any {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()

	info := map[string]any{
		"client_id":      c.config.ClientID,
		"host":           c.config.Host,
		"port":           c.config.Port,
		"status":         c.status.String(),
		"error_count":    c.errorCount,
		"connected_at":   c.connectedAt,
		"last_heartbeat": time.Unix(0, c.lastHeartbeatNano.Load()),
		"server_version": c.serverVersion,
	}

	if c.lastError != nil {
		info["last_error"] = c.lastError.Error()
	}

	return info
}

// ServerVersion returns the protocol version negotiated with TWS or IB Gateway.
// It returns zero before a handshake completes.
func (c *Connection) ServerVersion() int {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.serverVersion
}

// UsingTLS reports whether the established session negotiated TLS.
func (c *Connection) UsingTLS() bool {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.useTLS
}

// Protocol constants aligned with IBKR CLIENT_VERSION 66
const (
	// Handshake advertises compatibility starting at client version 100
	minClientVersion = 100

	// Minimum server version we accept: 124 = MIN_SERVER_VER_SYNT_REALTIME_BARS
	minServerVersionRequired = 124

	// Maximum tested version (TWS API Gateway v10.30+)
	maxClientVersion = 203

	// Version 203 = MIN_SERVER_VER_PROTOBUF_PLACE_ORDER
	// Required for protobuf-encoded placeOrder messages
	minServerVerProtoBufPlaceOrder = 203
	protoBufMsgID                  = 200

	// Version 200 = MIN_SERVER_VER_PARAMETRIZED_DAYS_OF_EXECUTIONS (TWS API
	// 10.30): reqExecutions carries lastNDays and specificDates after side.
	minServerVerParametrizedDaysOfExecutions = 200

	minServerVerManualOrderTime  = 169
	minServerVerRFQFields        = 187
	minServerVerUndoRFQFields    = 190
	minServerVerCMETaggingFields = 192

	// Required for startApi optional capabilities
	minServerVerStartAPICapab = 72

	// Message IDs from IBKR protocol
	msgTickPrice                              = 1
	msgTickSize                               = 2
	msgOrderStatus                            = 3
	msgErrMsg                                 = 4
	msgOpenOrder                              = 5
	msgAcctValue                              = 6
	msgPortfolioValue                         = 7
	msgAcctUpdateTime                         = 8
	msgNextValidID                            = 9
	msgContractData                           = 10
	msgExecDetails                            = 11
	msgExecDetailsEnd                         = 55
	msgCommissionReport                       = 59
	msgMarketDepth                            = 12
	msgMarketDepthL2                          = 13
	msgNewsBulletins                          = 14
	msgManagedAccts                           = 15
	msgReceiveFA                              = 16
	msgHistoricalData                         = 17
	msgHistoricalDataEnd                      = 108
	msgCurrentTimeMillis                      = 109
	msgBondContractData                       = 18
	msgTickOptionComputation                  = 21
	msgTickGeneric                            = 45
	msgTickString                             = 46
	msgTickEFP                                = 47
	msgCurrentTime                            = 49
	msgRealTimeBars                           = 50
	msgFundamentalData                        = 51
	msgContractDataEnd                        = 52
	msgOpenOrderEnd                           = 53
	msgAcctDownloadEnd                        = 54
	msgDeltaNeutralValidation                 = 56
	msgTickSnapshotEnd                        = 57
	msgMarketDataType                         = 58
	msgPosition                               = 61
	msgPositionEnd                            = 62
	msgAccountSummary                         = 63
	msgAccountSummaryEnd                      = 64
	msgVerifyMessageAPI                       = 65
	msgVerifyCompleted                        = 66
	msgDisplayGroupList                       = 67
	msgDisplayGroupUpdated                    = 68
	msgVerifyAndAuthMessageAPI                = 69
	msgVerifyAndAuthCompleted                 = 70
	msgPositionMulti                          = 71
	msgPositionMultiEnd                       = 72
	msgAccountUpdateMulti                     = 73
	msgAccountUpdateMultiEnd                  = 74
	msgSecurityDefinitionOptionalParameter    = 75
	msgSecurityDefinitionOptionalParameterEnd = 76
	msgSoftDollarTiers                        = 77
	msgFamilyCodes                            = 78
	msgSymbolSamples                          = 79
	msgMktDepthExchanges                      = 80
	msgTickNews                               = 81
	msgSmartComponents                        = 82
	msgTickReqParams                          = 83
	msgNewsProviders                          = 84
	msgNewsArticle                            = 85
	msgHistoricalNews                         = 86
	msgHistoricalNewsEnd                      = 87
	msgHeadTimestamp                          = 88
	msgHistogramData                          = 89
	msgHistoricalDataUpdate                   = 90
	msgRerouteMktDataReq                      = 91
	msgRerouteMktDepthReq                     = 92
	msgMarketRule                             = 93
	msgPnL                                    = 94
	msgPnLSingle                              = 95
	msgHistoricalTicks                        = 96
	msgHistoricalTicksBidAsk                  = 97
	msgHistoricalTicksLast                    = 98
	msgTickByTick                             = 99
	msgOrderBound                             = 100
	msgWSHMetaData                            = 104
	msgWSHEventData                           = 105
	msgSystemNotification                     = 204

	// msgInboundTap is no IBKR message: handlers registered under it see
	// every current-session inbound frame (tapInboundFrames).
	msgInboundTap = -1

	// Outgoing message IDs
	reqMktData                  = 1
	cancelMktData               = 2
	placeOrder                  = 3
	cancelOrder                 = 4
	reqOpenOrders               = 5
	reqAcctData                 = 6
	reqExecutions               = 7
	reqIds                      = 8
	reqContractData             = 9
	reqMktDepth                 = 10
	cancelMktDepth              = 11
	reqNewsBulletins            = 12
	cancelNewsBulletins         = 13
	setServerLogLevel           = 14
	reqAutoOpenOrders           = 15
	reqAllOpenOrders            = 16
	reqManagedAccts             = 17
	reqFA                       = 18
	replaceFA                   = 19
	reqHistoricalData           = 20
	exerciseOptions             = 21
	cancelHistoricalData        = 25
	reqCurrentTime              = 49
	reqRealTimeBars             = 50
	cancelRealTimeBars          = 51
	reqFundamentalData          = 52
	cancelFundamentalData       = 53
	reqCalcImpliedVolatility    = 54
	reqCalcOptionPrice          = 55
	cancelCalcImpliedVolatility = 56
	cancelCalcOptionPrice       = 57
	reqGlobalCancel             = 58
	reqMarketDataType           = 59
	reqPositions                = 61
	reqAccountSummary           = 62
	cancelAccountSummary        = 63
	cancelPositions             = 64
	verifyRequest               = 65
	verifyMessage               = 66
	queryDisplayGroups          = 67
	subscribeToGroupEvents      = 68
	updateDisplayGroup          = 69
	unsubscribeFromGroupEvents  = 70
	startAPI                    = 71
	reqPositionsMulti           = 74
	cancelPositionsMulti        = 75
	reqAccountUpdatesMulti      = 76
	cancelAccountUpdatesMulti   = 77
	reqSecDefOptParams          = 78
	reqWSHMetaData              = 100
	cancelWSHMetaData           = 101
	reqWSHEventData             = 102
	cancelWSHEventData          = 103
	// PnL subscription opcodes (TWS API EClient: REQ_PNL / CANCEL_PNL /
	// REQ_PNL_SINGLE / CANCEL_PNL_SINGLE). The numeric IDs collide with
	// inbound IDs on the msg* table (msgRerouteMktDepthReq=92,
	// msgMarketRule=93, msgPnL=94, msgPnLSingle=95) — that's fine, the
	// TWS protocol's outbound and inbound id spaces are separate.
	reqPnL          = 92
	cancelPnL       = 93
	reqPnLSingle    = 94
	cancelPnLSingle = 95
)

// suppressedMessageLogIDs keeps high-volume price, size, and computation
// frames out of debug logs during regular trading hours.
var suppressedMessageLogIDs = map[int]bool{
	msgTickPrice:             true, // Tick price updates (1)
	msgTickSize:              true, // Tick size updates (2)
	msgTickString:            true, // Tick string updates (46)
	msgTickGeneric:           true, // Generic tick updates (45)
	msgMarketDataType:        true, // Market data type (58)
	msgTickNews:              true, // Tick news (81)
	msgAccountSummary:        true, // Account summary (63)
	msgAccountSummaryEnd:     true, // Account summary end (64)
	msgAccountUpdateMulti:    true,
	msgAccountUpdateMultiEnd: true,
	msgPosition:              true, // Position updates (61)
	msgPositionEnd:           true, // Position sync complete (62)
	15:                       true, // Managed accounts
	9:                        true, // Next valid ID
	4:                        true, // Error messages (handled separately)
	msgCurrentTimeMillis:     true, // Heartbeat variant with ms precision (109)
}

var placeOrderBaseFields = []string{
	"3", "0", "0", "", "", "", "0.0", "", "", "SMART", "", "USD", "", "", "", "", "BUY", "0", "LMT", "0", "", "DAY", "", "", "", "0", "", "1", "0", "0", "0", "0", "0", "0", "0", "", "0", "", "", "", "", "", "", "", "0", "", "-1", "0", "", "", "0", "", "", "1", "1", "", "0", "", "", "", "", "", "0", "", "", "", "", "0", "", "", "", "", "", "", "", "", "", "", "0", "", "", "0", "0", "", "", "0", "", "0", "0", "0", "0", "", "", "", "", "", "", "0", "", "", "", "", "0", "0", "0", "", ""}

// handshake performs the initial IBKR protocol handshake
func (c *Connection) handshake() error {
	attemptPayloads := []string{
		fmt.Sprintf("v%d..%d", minClientVersion, maxClientVersion),
		fmt.Sprintf("v%d", maxClientVersion),
	}

	var sawNoData bool
	// peerEnded keeps the first no-data verdict in which the peer ended the
	// connection (EOF or reset in place of the reply) rather than staying
	// silent, so the final error still says which one it was.
	var peerEnded error

	for idx, payload := range attemptPayloads {
		if err := c.sendHandshakePayload(payload); err != nil {
			return fmt.Errorf("failed to send handshake payload %q: %w", payload, rejectedBeforeHandshake(err))
		}

		err := c.readHandshakeResponse()
		if err == nil {
			return nil
		}
		if errors.Is(err, errHandshakeNoData) {
			sawNoData = true
			// Both a hang-up and a silence retry the same way — the TLS
			// fallback's cue — but only the hang-up is a rejection.
			if peerEnded == nil && errors.Is(err, ErrRejectedBeforeHandshake) {
				peerEnded = err
			}
			c.logConnectAttempt("Client %d: no response to payload %q (attempt %d/%d)", c.config.ClientID, payload, idx+1, len(attemptPayloads))
			continue
		}
		return err
	}

	if sawNoData {
		if peerEnded != nil {
			return fmt.Errorf("no response from IBKR gateway after %d attempts: %w", len(attemptPayloads), peerEnded)
		}
		return fmt.Errorf("%w: no response from IBKR gateway after %d attempts", errHandshakeNoData, len(attemptPayloads))
	}

	return fmt.Errorf("handshake failed: no valid response format detected")
}

func (c *Connection) sendHandshakePayload(versionDescriptor string) error {
	descriptorBytes := append([]byte(versionDescriptor), '\x00')
	var lengthBuf [4]byte
	binary.BigEndian.PutUint32(lengthBuf[:], uint32(len(descriptorBytes)))

	var frame bytes.Buffer
	frame.Grow(4 + len(lengthBuf) + len(descriptorBytes))
	frame.WriteString("API\x00")
	frame.Write(lengthBuf[:])
	frame.Write(descriptorBytes)

	handshakeLogger.Infof("Client %d: sending descriptor %q", c.config.ClientID, versionDescriptor)
	return c.withTransport(true, func() error {
		_, err := c.conn.Write(frame.Bytes())
		return err
	})
}

func (c *Connection) readHandshakeResponse() error {
	const handshakeDeadline = 10 * time.Second
	if err := c.conn.SetReadDeadline(time.Now().Add(handshakeDeadline)); err != nil {
		return fmt.Errorf("handshake set deadline: %w", err)
	}
	defer c.conn.SetReadDeadline(time.Time{})

	head, err := c.reader.Peek(4)
	if err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake peek failed: %w", err)
	}

	first := head[0]
	if first == '-' || (first >= '0' && first <= '9') {
		return c.readAsciiHandshake()
	}
	return c.readLengthPrefixedHandshake()
}

func (c *Connection) readLengthPrefixedHandshake() error {
	var lengthBuf [4]byte
	if _, err := io.ReadFull(c.reader, lengthBuf[:]); err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read frame length: %w", err)
	}

	frameLen := int(binary.BigEndian.Uint32(lengthBuf[:]))
	if frameLen == 0 {
		return errHandshakeNoData
	}
	if frameLen < 0 || frameLen > 4096 {
		return fmt.Errorf("handshake frame length out of bounds: %d", frameLen)
	}

	payload := make([]byte, frameLen)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read frame payload: %w", err)
	}

	fieldsRaw := bytes.Split(payload, []byte{0})
	fields := make([]string, 0, len(fieldsRaw))
	for i, raw := range fieldsRaw {
		// Drop a trailing empty field if the payload ended with a null delimiter
		if i == len(fieldsRaw)-1 && len(raw) == 0 {
			continue
		}
		fields = append(fields, string(raw))
	}

	if len(fields) == 0 || fields[0] == "" {
		return errHandshakeNoData
	}

	serverVersion, err := strconv.Atoi(fields[0])
	if err != nil {
		return fmt.Errorf("invalid server version string %q: %w", fields[0], err)
	}

	if serverVersion == -1 {
		if len(fields) < 2 {
			return fmt.Errorf("handshake redirect requested but no target provided")
		}
		return fmt.Errorf("handshake redirect requested: %s", fields[1])
	}

	connTime := ""
	if serverVersion >= 20 {
		if len(fields) >= 2 {
			connTime = fields[1]
		} else {
			handshakeLogger.Warnf("Client %d: server version %d provided no time string", c.config.ClientID, serverVersion)
		}
	}

	if serverVersion < minServerVersionRequired {
		return fmt.Errorf("server version %d is too old (minimum: %d)", serverVersion, minServerVersionRequired)
	}

	c.serverVersion = serverVersion
	c.connTime = connTime
	handshakeLogger.Infof("Client %d: Server Version %d, Time %s (v100 frame)", c.config.ClientID, c.serverVersion, c.connTime)
	return nil
}

func (c *Connection) readAsciiHandshake() error {
	verStr, err := c.readHandshakeCString()
	if err != nil {
		if isHandshakeNoDataErr(err) {
			return handshakeNoData(err)
		}
		return fmt.Errorf("handshake read version string: %w", err)
	}
	if verStr == "" {
		return errHandshakeNoData
	}

	serverVersion, err := strconv.Atoi(verStr)
	if err != nil {
		return fmt.Errorf("invalid server version string %q: %w", verStr, err)
	}

	if serverVersion == -1 {
		redirect, err := c.readHandshakeCString()
		if err != nil {
			return fmt.Errorf("handshake read redirect target: %w", err)
		}
		return fmt.Errorf("handshake redirect requested: %s", redirect)
	}

	connTime := ""
	if serverVersion >= 20 {
		timeStr, err := c.readHandshakeCString()
		if err != nil {
			if !isHandshakeNoDataErr(err) {
				return fmt.Errorf("handshake read time: %w", err)
			}
		} else {
			connTime = timeStr
		}
	}

	if serverVersion < minServerVersionRequired {
		return fmt.Errorf("server version %d is too old (minimum: %d)", serverVersion, minServerVersionRequired)
	}

	c.serverVersion = serverVersion
	c.connTime = connTime
	handshakeLogger.Infof("Client %d: Server Version %d, Time %s (ascii)", c.config.ClientID, c.serverVersion, c.connTime)
	return nil
}

func (c *Connection) readHandshakeCString() (string, error) {
	data, err := c.reader.ReadString('\x00')
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(data, "\x00"), nil
}

// handshakeNoData is the no-data verdict for a failed read of the handshake
// reply. The peer ending the connection (EOF, reset) is a rejection before
// the handshake and says so in the chain; a timeout is a listener that has
// not answered. Both satisfy errHandshakeNoData for the retry and TLS
// fallback logic.
func handshakeNoData(err error) error {
	if wrapped := rejectedBeforeHandshake(err); wrapped != err {
		return fmt.Errorf("%w: %w", errHandshakeNoData, wrapped)
	}
	return errHandshakeNoData
}

// isHandshakeNoDataErr reports whether err means "the peer hung up or went
// silent before sending a handshake response", the trigger for the retry and
// TLS fallback logic:
//
//   - io.EOF / io.ErrUnexpectedEOF: graceful close after we sent the request.
//   - syscall.ECONNRESET: the peer reset the connection before any data.
//   - net.Error with Timeout(): the server accepted but did not reply in time.
func isHandshakeNoDataErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		return netErr.Timeout()
	}
	return false
}

// startAPI sends the start API message to initialize the connection
func (c *Connection) startAPI() error {
	fields := []any{startAPI, 2, c.config.ClientID}
	if c.serverVersion >= minServerVerStartAPICapab {
		// Optional capabilities placeholder – currently unused but must be omitted
		// entirely when the server version predates the field.
		fields = append(fields, "")
	}

	msg := c.encodeMsg(fields...)
	lengthBytes := make([]byte, 4)
	binary.BigEndian.PutUint32(lengthBytes, uint32(len(msg)))

	// Debug: hex dump START_API message
	c.logOutgoingMessageHex(msg)

	sendErr := c.withTransport(true, func() error {
		if c.writer == nil {
			return fmt.Errorf("%w: buffered writer not initialized before startAPI", errStartAPIFailed)
		}
		if _, err := c.writer.Write(lengthBytes); err != nil {
			return fmt.Errorf("%w: failed to send startAPI length: %w", errStartAPIFailed, err)
		}
		if _, err := c.writer.Write(msg); err != nil {
			return fmt.Errorf("%w: failed to send startAPI payload: %w", errStartAPIFailed, err)
		}
		c.logPacketOutbound(msg)
		if err := c.writer.Flush(); err != nil {
			return fmt.Errorf("%w: failed to flush startAPI payload: %w", errStartAPIFailed, err)
		}
		return nil
	})
	if sendErr != nil {
		return sendErr
	}

	// Read the startup burst until nextValidId has set the order-ID
	// namespace and managedAccounts has named the accounts. With "Download
	// open orders on connection" on, the burst opens with an openOrder and an
	// orderStatus per open order and openOrderEnd, then managedAccounts and
	// nextValidId, so its length grows with the open orders. Every message
	// read is processed: the open orders are wanted. Until 2026-10-19 the read
	// stopped after ten messages, and four open orders pushed nextValidId past
	// it. Only time spent waiting on the wire counts against the budget, not
	// the handlers' work on each message.
	budget := c.startupReadBudget
	if budget <= 0 {
		budget = defaultStartupReadBudget
	}
	remaining := budget
	defer c.conn.SetReadDeadline(time.Time{}) // Clear deadline

	// Track if we get error 326 (client ID already in use)
	var clientIDError error
	read := 0
	var stopped string
	epoch := c.BrokerSessionEpoch()

	graced := false
	for read < startupMessageCap && clientIDError == nil && !(c.BrokerIDNamespaceReady() && c.accountsEpoch.Load() == epoch) {
		if !graced && c.BrokerIDNamespaceReady() {
			remaining, graced = min(remaining, startupAccountsGrace), true
		}
		c.conn.SetReadDeadline(time.Now().Add(remaining))
		began := time.Now()
		msgBytes, err := c.readMessage()
		remaining -= time.Since(began)
		if err != nil {
			// Capture a client-ID-collision lastError observed mid-read so
			// the caller's retry loop branches on errClientIDInUse rather
			// than the read error itself.
			c.statusMu.RLock()
			if errors.Is(c.lastError, errClientIDInUse) {
				clientIDError = c.lastError
			}
			c.statusMu.RUnlock()

			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				stopped = fmt.Sprintf(" within %s", budget)
				break // The budget ran out before nextValidId
			}
			if errors.Is(err, io.EOF) {
				// EOF after startAPI: if the gateway told us our client ID
				// was in use, surface that specifically so Connect() stops
				// with the collision instead of retrying startAPI.
				c.statusMu.RLock()
				lastErr := c.lastError
				c.statusMu.RUnlock()
				if errors.Is(lastErr, errClientIDInUse) {
					return lastErr
				}
				if clientIDError != nil {
					return clientIDError
				}
				return fmt.Errorf("%w: connection closed by server after startAPI", errStartAPIFailed)
			}
			// Log but don't fail on read errors during initialization
			c.logReadFailure(connectLogger, true, err, "Error reading initial message: %v", err)
			stopped = fmt.Sprintf(" (read error: %v)", err)
			break
		}
		read++

		// Process the initial message
		c.processMessage(msgBytes)

		c.statusMu.RLock()
		if errors.Is(c.lastError, errClientIDInUse) {
			clientIDError = c.lastError
		}
		c.statusMu.RUnlock()
	}

	// If we detected client ID error, return it
	if clientIDError != nil {
		return clientIDError
	}
	if !c.BrokerIDNamespaceReady() {
		return c.sessionNotStarted(read, fmt.Errorf("%w: %w after %d messages%s", errStartAPIFailed, errNoNextValidID, read, stopped))
	}

	return nil
}

// sessionNotStarted records a START_API the Gateway accepted without the
// session starting, with the messages it sent first, and returns err. An
// attempt that fails before START_API clears it with a nil err, so the
// failure reported is always the latest attempt's.
func (c *Connection) sessionNotStarted(read int, err error) error {
	c.startAPIMu.Lock()
	c.sessionStartErr, c.sessionStartRead = err, read
	c.startAPIMu.Unlock()
	return err
}

// SessionStartFailure reports why the latest connect attempt's API session
// did not start after the Gateway accepted the socket and answered the
// version handshake, and how many messages the Gateway sent after START_API.
// It is readable while Connect is still retrying, and nil before such a
// failure and once a session starts.
func (c *Connection) SessionStartFailure() (messages int, err error) {
	if c == nil {
		return 0, nil
	}
	c.startAPIMu.Lock()
	defer c.startAPIMu.Unlock()
	return c.sessionStartRead, c.sessionStartErr
}

// readMessages continuously reads messages from the connection.
// Wrapped in a panic guard because this goroutine is the only consumer of
// the read side: a recovered panic in a decoder or handler becomes a
// disconnect, so the reconnect path can take over after malformed wire data
// without letting the only receipt reader die silently.
func (c *Connection) readMessages() {
	defer c.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			connectLogger.Errorf("readMessages panic recovered (Client ID: %d): %v\n%s",
				c.config.ClientID, r, debug.Stack())
			c.handleDisconnection(fmt.Errorf("reader panic: %v", r))
		}
	}()
	c.signalReadStarted()
	epoch := c.BrokerSessionEpoch()

	for {
		select {
		case <-c.stopChan:
			return
		default:
			if c.conn == nil {
				c.handleDisconnection(io.EOF)
				return
			}
			// Read message with timeout
			c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))

			msgBytes, err := c.readMessage()
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					// Timeout is expected, continue
					continue
				}
				if err == io.EOF {
					c.logOwnedWarn(ibkrLogger, "Connection closed by server")
					c.handleDisconnection(err)
					return
				}
				if errors.Is(err, net.ErrClosed) {
					// Only this side closes its own socket: Disconnect and
					// the connect retry both do so to unblock this read. The
					// reader is being told to stop, not losing the stream.
					connectLogger.Debugf("Reader stopped on closed socket (Client ID: %d)", c.config.ClientID)
					c.handleDisconnection(err)
					return
				}
				// Any other error means stream alignment is uncertain —
				// "message too large" is the canonical case: a length
				// prefix that overflowed the cap leaves the reader
				// positioned in the middle of the previous frame's body,
				// so continuing reads garbage as length prefixes
				// indefinitely (one production incident hit 500k+ such
				// errors before disconnect). Fail fast: log, signal
				// disconnect, let reconnect logic rebuild a clean stream.
				c.logReadFailure(ibkrLogger, true, err, "Error reading message: %v", err)
				c.handleDisconnection(err)
				return
			}

			// Process the message, and keep the reader's own share of the
			// time (reader_load.go).
			began := time.Now()
			c.readerLoad.begin(began)
			c.processMessageAtEpoch(msgBytes, epoch)
			done := time.Now()
			if rolled, load := c.readerLoad.observe(int(c.lastInboundMsgID.Load()), done.Sub(began), done); rolled && load.BusyPct() >= readerBusyWarnPct {
				ibkrLogger.Warnf("[cid=%d] %s; answers from IBKR queue behind them", c.config.ClientID, load)
			}

			// Receipt freshness belongs to the exact socket that delivered the
			// frame. A retired reader must not make its successor look healthy.
			c.recordHeartbeatAtEpoch(epoch, time.Now().UnixNano())
		}
	}
}

// processMessage handles incoming messages from IBKR
func (c *Connection) processMessage(msgBytes []byte) {
	c.processMessageAtEpoch(msgBytes, c.BrokerSessionEpoch())
}

func (c *Connection) processMessageAtEpoch(msgBytes []byte, epoch uint64) {
	fields := c.decodeMessage(msgBytes)
	if len(fields) == 0 {
		return
	}

	// First field is always the message ID, an int32 on the wire.
	parsedID, err := strconv.ParseInt(fields[0], 10, 32)
	if err != nil {
		ibkrLogger.Warnf("[WARNING] Invalid message ID: %v", err)
		return
	}
	msgID := int(parsedID)

	c.lastInboundMsgID.Store(int32(parsedID))
	if c.wireTap != nil {
		c.wireTap.RecordInbound(msgID, msgBytes, fields)
	}
	if epoch != c.BrokerSessionEpoch() {
		// Only epoch-aware order handlers may observe a stale frame, solely so
		// their owner can fail closed. Never run legacy handlers or mutate the
		// current session's request, farm, portfolio, or local-order state.
		defer c.rlockPublication()()
		c.dispatchStaleInboundMessage(msgID, fields, epoch)
		return
	}

	// Run after the receipt and every lease have been released.
	switch msgID {
	case msgTickPrice, msgTickSize, msgTickString, msgTickGeneric, msgMarketDataType, msgAcctValue, msgPortfolioValue, msgAcctUpdateTime, msgAcctDownloadEnd, msgAccountSummary, msgManagedAccts, msgPnL, msgPnLSingle, msgErrMsg, msgSystemNotification:
		if c.displayChanged != nil {
			defer c.displayChanged()
		}
	}

	// The first atomic check above is an inexpensive fast path. Every ordinary
	// inbound frame then takes a final generation lease across all mutations
	// and legacy callbacks, so a retired reader cannot contaminate the next
	// socket's portfolio/account/request authority after reconnect begins.
	// msgErrMsg and msgSystemNotification own equivalent scoped leases because
	// they must run outbound recovery only after release. Broker-scope frames
	// take publication W before this generation lease so daemon unpublication
	// cannot deadlock behind a reader that is itself waiting for publication.
	// The two small typed receipt handlers below take their own leases around
	// their sole mutation.
	switch msgID {
	case msgErrMsg, msgSystemNotification, msgCurrentTimeMillis, msgMarketDataType:
	case msgPnL, msgPnLSingle:
		if c.publicationBarrier != nil {
			c.publicationBarrier.RLock()
			defer c.publicationBarrier.RUnlock()
		}
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			return
		}
		if c.evidenceBarrier != nil {
			c.evidenceBarrier.RLock()
			defer c.evidenceBarrier.RUnlock()
		}
	case msgManagedAccts, msgAccountSummary:
		if c.publicationBarrier != nil {
			c.publicationBarrier.Lock()
			defer c.publicationBarrier.Unlock()
		}
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			return
		}
		if c.evidenceBarrier != nil {
			c.evidenceBarrier.RLock()
			defer c.evidenceBarrier.RUnlock()
		}
	case msgOpenOrder, msgOrderStatus, msgExecDetails, msgTickOptionComputation:
		// The Connector's handlers for these frames publish under the
		// publication read side, so it is taken here, ahead of the inbound
		// lease. Taken inside the handler it inverted the order, and on
		// 2026-11-17 an order status, an account read and the reconnect's
		// publication held each other for four and a half hours.
		if c.messageAfterInitialEpochCheck != nil {
			c.messageAfterInitialEpochCheck(msgID)
		}
		defer c.rlockPublication()()
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			c.dispatchStaleInboundMessage(msgID, fields, epoch)
			return
		}
	default:
		if c.messageAfterInitialEpochCheck != nil {
			c.messageAfterInitialEpochCheck(msgID)
		}
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			c.dispatchStaleInboundMessage(msgID, fields, epoch)
			return
		}
	}

	// Only log unusual messages for debugging
	if msgID != 0 && !suppressedMessageLogIDs[msgID] && msgID != msgCurrentTime {
		ibkrLogger.Debugf("Received message ID %d with %d fields", msgID, len(fields))
	}
	if orderID, ok := inboundOrderID(msgID, fields); ok {
		c.observeInboundOrderIDAtEpoch(orderID, epoch)
	}
	statusDisposition := previewStatusOrdinary
	if msgID == msgOpenOrder {
		c.observeReportedOwnOrderAtEpoch(fields, epoch)
	} else if msgID == msgOrderStatus {
		statusDisposition = c.observeReportedOrderStatusAtEpoch(fields, epoch)
	}
	if msgID == msgOpenOrder || msgID == msgOpenOrderEnd {
		c.openOrderObserverMu.RLock()
		observer := c.openOrderObserver
		c.openOrderObserverMu.RUnlock()
		if observer != nil {
			observer(msgID, fields, epoch)
		}
	}

	// A diagnostics tap (a bond lookup's wire record) sees every
	// current-session frame before the frame's own handlers run.
	if c.inboundTaps.Load() > 0 {
		c.dispatchHandlers(msgInboundTap, fields, epoch)
	}

	if msgID == msgOrderStatus {
		c.dispatchOrderStatusObserver(fields, epoch, statusDisposition)
	}

	// Handle common messages
	switch msgID {
	case msgNextValidID:
		if id, ok := parseNextValidOrderID(fields); ok {
			c.observeNextValidOrderIDAtEpoch(id, epoch)
			if c.config.ClientID == 1 {
				ibkrLogger.Infof("Next Valid Order ID: %d", id)
			}
		}
	case msgCurrentTimeMillis:
		if len(fields) > 1 {
			if ms, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				c.recordHeartbeatAtEpoch(epoch, ms*int64(time.Millisecond))
			}
		}
	case msgManagedAccts:
		c.accountsEpoch.Store(epoch)
		if acct := managedAccountsField(fields); acct != "" {
			c.accountMu.Lock()
			c.account = acct
			c.managedAccounts = parseManagedAccounts(acct)
			c.accountMu.Unlock()
			// The canonical primary client logs this account-wide notice; auxiliary
			// clients receive the same payload and would duplicate it.
			if c.config.ClientID == 1 {
				ibkrLogger.Infof("Managed Accounts: %s", acct)
			}
		}
	case msgErrMsg:
		if c.errorMessageAfterInitialEpochCheck != nil {
			c.errorMessageAfterInitialEpochCheck()
		}
		c.processErrorMessageAtEpoch(fields, epoch)
	case msgCurrentTime:
		// IBKR heartbeat - silently process to maintain connection
		// The timestamp is available in fields[2] if needed for debugging
	case msgPosition:
		c.handlePosition(fields)
	case msgPositionEnd:
		portfolioLogger.Infof("Position sync complete")
		c.completePositionsSnapshot()
		// Signal that positions are complete
		select {
		case c.positionsEndChan <- struct{}{}:
		default:
			// Channel already has a signal
		}
	case msgPositionMulti, msgPositionMultiEnd:
		// Retired request IDs carry private holdings too; consume their late
		// callbacks without falling through to generic unhandled-frame logs.
		c.dispatchHandlers(msgID, fields, epoch)
		return
	case msgAccountSummary:
		c.handleAccountSummaryUnderBrokerScopeLease(fields)
	case msgAccountSummaryEnd:
		// Wire-cadence event: at Info this line alone dominated the log
		// (~9% of volume observed 2026-06-11).
		portfolioLogger.Debugf("Account summary sync complete")
		c.signalSummaryEnd(fields)
		// Legacy shared signal for WaitForAccountSummaryEnd callers
		select {
		case c.acctSummaryEndChan <- struct{}{}:
		default:
			// Channel already has a signal
		}
	case msgAccountUpdateMulti, msgAccountUpdateMultiEnd:
		c.handleCurrencyProbeMessage(msgID, fields, epoch)
	case msgPortfolioValue:
		c.handlePortfolioValue(fields)
	case msgAcctValue:
		c.handleAccountValue(fields)
	case msgAcctUpdateTime:
		// fields: [msgID, version, HH:MM]. fields[1] is the protocol
		// version (always "1") — logging it instead of the timestamp
		// misdirected the debugging in issue #12.
		if len(fields) > 2 {
			// Wire-cadence event, streamed continuously while account
			// updates are subscribed; at Info it was 75% of all daemon
			// log volume (observed 2026-06-11).
			portfolioLogger.Debugf("Account update time: %s", fields[2])
		}
		c.portfolioProjectionMu.Lock()
		c.portfolioHealthMu.Lock()
		if c.portfolioHealth.ScopeConflictAt.IsZero() && c.portfolioHealth.InvalidPayloadAt.IsZero() {
			c.portfolioHealth.LastUpdateAt = time.Now().UTC()
		}
		c.portfolioHealthMu.Unlock()
		c.portfolioProjectionMu.Unlock()
	case msgAcctDownloadEnd:
		portfolioLogger.Infof("Account download complete")
		account := ""
		if len(fields) > 2 {
			account = fields[2]
		}
		completedAt := time.Now().UTC()
		c.portfolioWire.endMarkers.Add(1)
		c.observeAccountStreamEnd(account, completedAt)
		c.completePortfolioDownload(account, completedAt)
	case msgMarketDataType:
		c.processMarketDataTypeAtEpoch(fields, epoch)
		c.dispatchHandlers(msgMarketDataType, fields, epoch)
	case msgSystemNotification:
		if c.systemNoticeAfterInitialEpochCheck != nil {
			c.systemNoticeAfterInitialEpochCheck()
		}
		c.processSystemNoticeMessageAtEpoch(fields, epoch)
	case msgTickNews:
		// News tick - handle silently for now
		// Format: [msgID, reqID, timeStamp, providerCode, articleID, headline, extraData]
	case msgTickString:
		// String ticks carry broker trade times as well as exchange names.
		c.dispatchHandlers(msgTickString, fields, epoch)
	case msgTickGeneric:
		// Generic tick data (e.g., 106 = Option Implied Volatility)
		// Format: [msgID, version, reqID, tickType, value]
		// Route to a registered handler if present so upstream components can
		// capture items like option implied volatility (tick 106).
		if c.dispatchHandlers(msgTickGeneric, fields, epoch) {
			return
		}
	case msgSecurityDefinitionOptionalParameter, msgSecurityDefinitionOptionalParameterEnd:
		// reqSecDefOptParams (78) responses arrive once per exchange (75) before
		// a single end marker (76). Connector.FetchOptionExpiries registers
		// per-message handlers via RegisterHandler; route both IDs there.
		c.dispatchHandlers(msgID, fields, epoch)
		return
	default:
		// Check for registered handler
		if c.dispatchHandlers(msgID, fields, epoch) {
		} else if isBenignUnhandledMessage(msgID) {
			// Contract details may arrive even when the connector did not register a handler.
			// Avoid logging warnings for these routine responses.
			return
		} else {
			ibkrLogger.Warnf("[WARNING] Unhandled message ID %d: %v", msgID, fields)
		}
	}
}

func (c *Connection) dispatchStaleInboundMessage(msgID int, fields []string, epoch uint64) {
	switch msgID {
	case msgOpenOrder, msgOrderStatus, msgExecDetails:
		if msgID == msgOrderStatus {
			c.dispatchOrderStatusObserver(fields, epoch, previewStatusOrdinary)
		}
		c.dispatchEpochHandlers(msgID, fields, epoch)
	case msgErrMsg:
		// The Connector-owned handler publishes only an exact stale receipt;
		// any returned outbound action is intentionally discarded.
		_ = c.dispatchErrorPostAction(fields, epoch)
		c.dispatchEpochHandlers(msgID, fields, epoch)
	case msgSystemNotification:
		c.dispatchStaleSystemNotice(fields, epoch)
	}
}

// processErrorMessageAtEpoch keeps the final epoch check, all current-session
// side effects, and legacy handler delivery in one inbound-generation read
// section. The scoped defer is intentional: a panicking handler must not leave
// reconnect permanently unable to advance the socket generation. Stale-frame
// receipt handlers run only after the lock is released and never reach the
// current-session legacy surface.
func (c *Connection) processErrorMessageAtEpoch(fields []string, epoch uint64) {
	current := false
	var postLease []func()
	func() {
		defer c.rlockPublication()()
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			return
		}
		current = true
		if len(fields) > 3 {
			code, _ := strconv.Atoi(fields[3])
			if c.consumeSummaryProbeError(fields[2], code, epoch) || c.consumeCurrencyProbeError(fields[2], code, epoch) {
				// Keep pacing, connection loss and all existing numeric-code recovery,
				// but never pass diagnostic broker prose to log/recovery surfaces.
				fields = append([]string(nil), fields...)
				for i := 4; i < len(fields); i++ {
					fields[i] = ""
				}
				if len(fields) > 4 {
					fields[4] = "settlement diagnostic broker notice"
				}
			}
		}
		if post := c.handleErrorMessage(fields, epoch); post != nil {
			postLease = append(postLease, post)
		}
		if post := c.dispatchErrorPostAction(fields, epoch); post != nil {
			postLease = append(postLease, post)
		}
		// Also forward to registered error handlers for higher-level recovery.
		// The read lock makes current-session delivery atomic with epoch rollover.
		c.dispatchHandlers(msgErrMsg, fields, epoch)
	}()
	if !current {
		c.dispatchEpochHandlers(msgErrMsg, fields, epoch)
		return
	}
	for _, post := range postLease {
		post()
	}
}

// processSystemNoticeMessageAtEpoch gives msg-204 the same final socket-
// generation lease as msgErrMsg. All current-session parsing, Connector
// mutations, and legacy handler delivery complete under inboundEpochMu.R.
// Stale receipts reach only the epoch-aware owner; outbound actions run after
// the lease is released.
func (c *Connection) processSystemNoticeMessageAtEpoch(fields []string, epoch uint64) {
	current := false
	var postLease func()
	func() {
		defer c.rlockPublication()()
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if epoch != c.BrokerSessionEpoch() {
			return
		}
		current = true
		postLease = c.handleSystemNotificationAtEpoch(fields, epoch)
		c.dispatchHandlers(msgSystemNotification, fields, epoch)
	}()
	if !current {
		defer c.rlockPublication()()
		c.dispatchStaleSystemNotice(fields, epoch)
		return
	}
	if postLease != nil {
		postLease()
	}
}

func isBenignUnhandledMessage(msgID int) bool {
	switch msgID {
	case msgContractData, msgBondContractData, msgContractDataEnd, msgCommissionReport:
		return true
	default:
		return false
	}
}

// getErrorDescription returns a human-readable description for IBKR error codes
func getErrorDescription(code int) string {
	switch code {
	// Low-numbered error codes (1-99)
	case 1:
		return "Requested market data is not available"
	case 2:
		return "Requested market data is not subscribed"
	case 3:
		return "Requested market data cannot be retrieved"
	case 4:
		return "Market data request error"

	// Connection and System Status (2100-2199)
	case 2104:
		return "Market data farm connected"
	case 2106:
		return "Historical data farm connected"
	case 2107:
		return "Historical data farm connected (inactive)"
	case 2108:
		return "Market data farm disconnected"
	case 2110:
		return "Connectivity between TWS and server is broken"
	case 2119:
		return "Market data farm connection is OK"
	case 2158:
		return "Security definition data farm connected"

	// Market Data Errors (300-399)
	case 320:
		return "Reading request error - Invalid ticker or exchange"
	case 321:
		return "Error validating request"
	case 322:
		return "Error processing request - Duplicate ticker ID"
	case 326:
		return "Unable to connect as client id is already in use. Retry with unique client id"
	case 354:
		return "Requested market data is not subscribed"

	// Order and Trading Errors (100-199)
	case 110:
		return "Price does not conform to minimum price variation"
	case 161:
		return "Cancel attempted when order is not in a cancellable state"
	case 162:
		return "Historical market data service error"

	// Connection Errors (500-599)
	case 502:
		return "Couldn't connect to TWS"
	case 503:
		return "The TWS is out of date and must be upgraded"
	case 504:
		return "Not connected to TWS"

	// Account and Position Errors (400-449)
	case 430:
		return "The account code is required for this operation"
	case 431:
		return "Invalid account code"

	default:
		return ""
	}
}

// handleErrorMessage processes error messages from IBKR
func (c *Connection) handleErrorMessage(fields []string, epoch uint64) (postLease func()) {
	if len(fields) < 3 {
		ibkrLogger.Warnf("[WARNING] Invalid error message: %v", fields)
		return
	}

	// Expected layout: [msgId(4), version, reqId, errorCode, errorMsg]
	reqID := ""
	errorCode := ""
	errorMsg := ""
	if len(fields) > 2 {
		reqID = fields[2]
	}
	if len(fields) > 3 {
		errorCode = fields[3]
	}
	if len(fields) > 4 {
		errorMsg = fields[4]
	} else if len(fields) > 3 {
		errorMsg = fields[3]
	}

	// Check the error code to determine if it's informational or an actual error
	code, _ := strconv.Atoi(errorCode)
	isHMDSPacing := code == 162 && strings.Contains(strings.ToLower(errorMsg), "pacing")
	if (code == 100 || isHMDSPacing) && epoch == c.BrokerSessionEpoch() && c.rateLimiter != nil {
		// 100 is the socket-wide message rate and may stop all traffic; a
		// historical pacing violation pauses historical requests only, never
		// an order, a preview or an account read.
		if isHMDSPacing {
			c.rateLimiter.recordHistoricalPacingError()
		} else {
			c.rateLimiter.recordRateLimitError()
		}
	}

	// Log important errors for debugging
	if code >= 300 && code < 400 {
		ibkrLogger.Debugf("[cid=%d] Market data error for reqID %s: code=%s, msg=%s", c.config.ClientID, reqID, errorCode, errorMsg)
	} else if code == 200 || code == 162 || code == 10197 {
		// Market data subscription errors
		ibkrLogger.Debugf("[cid=%d] Market data subscription error for reqID %s: code=%s, msg=%s", c.config.ClientID, reqID, errorCode, errorMsg)
	}

	// Sometimes IBKR sends the error code in the message field
	// Check if errorMsg is just a number (another error code)
	if msgCode, err := strconv.Atoi(errorMsg); err == nil {
		// The message is an error code, look up its description
		if desc := getErrorDescription(msgCode); desc != "" {
			errorMsg = desc
		} else {
			errorMsg = fmt.Sprintf("Error code %d", msgCode)
		}
	}

	// Get human-readable description for the main error code
	description := getErrorDescription(code)
	if description != "" && errorMsg == errorCode {
		// Only replace if errorMsg is just the code repeated
		errorMsg = description
	}

	// IBKR informational codes (not actual errors)
	// These codes indicate successful connections to various data farms
	switch code {
	case 2104, 2106, 2107, 2158, 2119, 2169:
		// These are normal connection confirmations, suppress them
		// They just confirm the data farms are connected
		return
	}

	// Warning level codes
	if code >= 2100 && code < 2200 {
		ibkrLogger.Warnf("[cid=%d] %s", c.config.ClientID, errorMsg)
	} else if code == 502 || code == 503 || code == 504 {
		// Connection errors - these are critical
		ibkrLogger.Errorf("[cid=%d] Critical Error: %s (Code %d)", c.config.ClientID, errorMsg, code)
		// Ending the session pauses the transport, and a sender inside the
		// transport waits for the publication read side this frame holds. It
		// runs once the frame's leases are released, like every send.
		postLease = func() { c.handleDisconnection(fmt.Errorf("connection error %d: %s", code, errorMsg)) }
	} else if code == 326 {
		// Client ID already in use — surface as the sentinel so the
		// connect retry loop branches on errors.Is rather than substring-
		// matching this exact format string.
		ibkrLogger.Infof("[cid=%d] System notice: %s", c.config.ClientID, errorMsg)
		c.statusMu.Lock()
		c.lastError = clientIDInUseError(c.config.ClientID, errorMsg)
		c.statusMu.Unlock()
	} else if code == 200 {
		ibkrLogger.Warnf("[cid=%d] Market Data Error (ReqID %s): %s", c.config.ClientID, reqID, errorMsg)
		if rid, err := strconv.Atoi(reqID); err == nil {
			c.releaseMarketDataSlotAtEpoch(rid, epoch)
		}
	} else if code == 320 || code == 321 || code == 322 || code == 354 {
		// Market data errors
		ibkrLogger.Warnf("[cid=%d] Market Data Error (ReqID %s): %s", c.config.ClientID, reqID, errorMsg)
		if code == 354 {
			if rid, err := strconv.Atoi(reqID); err == nil {
				c.releaseMarketDataSlotAtEpoch(rid, epoch)
			}
		}
	} else if code == 10197 {
		// Competing live session blocks real-time data; switch to delayed
		ibkrLogger.Warnf("[cid=%d] Market Data Error (ReqID %s): %s", c.config.ClientID, reqID, errorMsg)
		if c.markCompetingLiveSession(reqID) {
			// Never enter outbound pacing/transport while holding inboundEpochMu.R:
			// reconnect pauses transport before taking inboundEpochMu.W. The exact
			// epoch-bound send below runs only after the inbound lease is released.
			postLease = func() {
				if err := c.setMarketDataTypeAtEpoch(3, epoch); err != nil {
					ibkrLogger.Errorf("[cid=%d] Failed to request delayed market data after 10197: %v", c.config.ClientID, err)
				} else {
					ibkrLogger.Warnf("[cid=%d] Forced delayed market data after 10197 (%s)", c.config.ClientID, errorMsg)
				}
			}
		}
	} else if code < 0 || code == 0 {
		// Codes -1 or 0 often contain system messages
		if errorMsg != "" && errorMsg != "0" {
			// Check if this is one of the informational messages we want to suppress
			if errorMsg == "Market data farm connected" ||
				errorMsg == "Historical data farm connected" ||
				errorMsg == "Historical data farm connected (inactive)" ||
				errorMsg == "Security definition data farm connected" {
				// Suppress these repetitive connection confirmations
				return
			}
			// Only log if it's not just the code number
			if _, err := strconv.Atoi(errorMsg); err != nil {
				ibkrLogger.Infof("[cid=%d] System: %s", c.config.ClientID, errorMsg)
				// Some gateway builds emit the client-ID-in-use notice
				// without a numeric code — recognise the substring once
				// here and convert to the sentinel so downstream branches
				// stay free of string matching.
				errLower := strings.ToLower(errorMsg)
				if strings.Contains(errLower, "unable to connect as client id") ||
					strings.Contains(errLower, "client id is already in use") ||
					strings.Contains(errLower, "client id already in use") {
					c.statusMu.Lock()
					c.lastError = fmt.Errorf("%w: %s", errClientIDInUse, errorMsg)
					c.statusMu.Unlock()
				}
			}
		}
	} else {
		// Other errors
		ibkrLogger.Warnf("[cid=%d] Error (ReqID %s): %s (Code %d)", c.config.ClientID, reqID, errorMsg, code)
	}
	return postLease
}

// HasCompetingLiveSession returns true if IBKR reported code 10197 for this connection.
func (c *Connection) HasCompetingLiveSession() bool {
	c.competingMu.RLock()
	defer c.competingMu.RUnlock()
	return c.competingLiveSession
}

func (c *Connection) markCompetingLiveSession(reqID string) bool {
	c.competingMu.Lock()
	already := c.competingLiveSession
	c.competingLiveSession = true
	c.competingMu.Unlock()

	if already {
		return false
	}

	ibkrLogger.Warnf("[cid=%d] 10197 competing live session detected (reqID=%s) – requesting delayed market data", c.config.ClientID, reqID)
	return true
}

type marketDataSlot struct {
	epoch    uint64
	acquired time.Time
	owner    string
	// cancelOwed marks a line whose cancel is still to be sent
	// (settleMarketDataCancel).
	cancelOwed bool
}

// logMarketDataSlotCensus reports bounded owner/age counts, never contracts or
// request IDs. One record per minute is enough to diagnose persistent holders.
func (c *Connection) logMarketDataSlotCensus() {
	now := time.Now()
	c.marketDataSlotsMu.Lock()
	defer c.marketDataSlotsMu.Unlock()
	if now.Sub(c.marketDataCensusAt) < time.Minute {
		return
	}
	c.marketDataCensusAt = now
	owners := map[string]int{}
	var oldest time.Duration
	// owed counts lines whose cancel has not reached the Gateway yet.
	owed := 0
	for _, slot := range c.marketDataSlots {
		owners[slot.owner]++
		oldest = max(oldest, now.Sub(slot.acquired))
		if slot.cancelOwed {
			owed++
		}
	}
	marketLogger.Warnf("market data pool saturated: holders=%d owners=%v oldest=%s cancel_owed=%d", len(c.marketDataSlots), owners, oldest.Round(time.Second), owed)
}

// acquireMarketDataSlot acquires a market data slot and records the holding
// reqID so subsequent releases (by error or by Cancel) are idempotent.
func (c *Connection) acquireMarketDataSlot(ctx context.Context, reqID int, owner ...string) error {
	label := "unknown"
	if len(owner) != 0 {
		label = owner[0]
	}
	return c.acquireMarketDataSlotForEpoch(ctx, reqID, c.BrokerSessionEpoch(), label)
}

func (c *Connection) acquireMarketDataSlotForEpoch(ctx context.Context, reqID int, epoch uint64, owner string) error {
	if c.rateLimiter == nil {
		return nil
	}
	if c.rateLimiter.marketDataSubs.Count() == cap(c.rateLimiter.marketDataSubs.ch) {
		c.logMarketDataSlotCensus()
	}
	if err := c.rateLimiter.marketDataSubs.acquireUntil(ctx, c.marketDataAdmissionEnded(c.outboundSessionState.Load())); err != nil {
		return err
	}
	c.marketDataSlotsMu.Lock()
	err := ctx.Err()
	if err == nil && c.BrokerSessionEpoch() != epoch {
		err = fmt.Errorf("broker socket generation changed during market-data slot admission")
	}
	if err == nil {
		if _, exists := c.marketDataSlots[reqID]; exists {
			err = fmt.Errorf("market-data request already owns a slot")
		}
	}
	if err != nil {
		c.marketDataSlotsMu.Unlock()
		c.rateLimiter.ReleaseMarketDataSlot()
		return err
	}
	c.marketDataSlots[reqID] = marketDataSlot{epoch: epoch, acquired: time.Now(), owner: owner}
	c.marketDataSlotsMu.Unlock()
	return nil
}

// errMarketDataAdmissionEnded refuses a request whose session ended while it
// waited for a market-data line.
var errMarketDataAdmissionEnded = errors.New("broker session ended while the request waited for a market-data line")

// closedMarketDataAdmission is the admission of a session that has ended.
var closedMarketDataAdmission = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// marketDataAdmissionEnded returns a channel that closes when the outbound
// session generation admitted ends. A line held on a session is released by
// its holder or, on a Connection that reconnects, wholesale at the reconnect
// (invalidateUnstampedObservationAuthority). The daemon redials on a new
// Connection instead, so the old pool is never drained and a request parked
// on it would wait for as long as its context lives: on 2026-11-18 the
// dealer-gamma refresh, whose context has no deadline, was parked on a full
// pool when the 16:30:48 redial replaced the connection, and no gamma was
// computed until the daemon restarted. It is the line pool's counterpart of
// withSessionTransport. A request that arrives with no live session (the
// state's low bit) is refused at once: no line can be requested then.
func (c *Connection) marketDataAdmissionEnded(admitted uint64) <-chan struct{} {
	c.marketDataSlotsMu.Lock()
	defer c.marketDataSlotsMu.Unlock()
	if admitted&1 != 0 || c.outboundSessionState.Load() != admitted {
		return closedMarketDataAdmission
	}
	if c.marketDataAdmission == nil {
		c.marketDataAdmission = make(chan struct{})
	}
	return c.marketDataAdmission
}

// endMarketDataAdmission wakes every request waiting for a line on the
// outbound session generation that was just revoked.
func (c *Connection) endMarketDataAdmission() {
	c.marketDataSlotsMu.Lock()
	if c.marketDataAdmission != nil {
		close(c.marketDataAdmission)
		c.marketDataAdmission = nil
	}
	c.marketDataSlotsMu.Unlock()
}

// releaseMarketDataSlot releases a market data slot iff this reqID currently
// holds one. Error handlers and CancelMarketData both call this for the same
// reqID; the bookkeeping makes the call idempotent so the underlying semaphore
// never over-releases.
func (c *Connection) releaseMarketDataSlot(reqID int) {
	c.releaseMarketDataSlotAtEpoch(reqID, 0)
}

// releaseMarketDataSlotAtEpoch releases reqID only when its slot belongs to
// epoch. A zero epoch is the compatibility form for a current synchronous
// caller. Exact stale cleanup uses a nonzero epoch so a retired subscription
// can never release a successor socket's reused request ID.
func (c *Connection) releaseMarketDataSlotAtEpoch(reqID int, epoch uint64) {
	if c.rateLimiter == nil {
		return
	}
	c.marketDataSlotsMu.Lock()
	slot, held := c.marketDataSlots[reqID]
	if held && (epoch == 0 || slot.epoch == epoch) {
		delete(c.marketDataSlots, reqID)
	} else {
		held = false
	}
	c.marketDataSlotsMu.Unlock()
	if held {
		c.rateLimiter.ReleaseMarketDataSlot()
	}
}

func (c *Connection) registerStartAPIFailure() time.Duration {
	c.startAPIMu.Lock()
	defer c.startAPIMu.Unlock()

	c.startAPIFailures++
	c.lastStartAPIFailure = time.Now()

	switch {
	case c.startAPIFailures == 1:
		return 2 * time.Second
	case c.startAPIFailures == 2:
		return 5 * time.Second
	case c.startAPIFailures <= 4:
		return 15 * time.Second
	case c.startAPIFailures <= 6:
		return 30 * time.Second
	default:
		return time.Minute
	}
}

func (c *Connection) resetStartAPIFailure() {
	c.startAPIMu.Lock()
	c.startAPIFailures = 0
	c.lastStartAPIFailure = time.Time{}
	c.sessionStartErr, c.sessionStartRead = nil, 0
	c.startAPIMu.Unlock()
}

// handlePosition processes position updates from IBKR
func (c *Connection) handlePosition(fields []string) {
	// IBKR Position message format (msgID 61, version 3):
	// For stocks (13 fields):
	// 0: msgID (61)
	// 1: version (3)
	// 2: account
	// 3: conId
	// 4: symbol
	// 5: secType
	// 6: multiplier (or 0.0)
	// 7: exchange
	// 8: currency
	// 9: localSymbol
	// 10: tradingClass
	// 11: position
	// 12: avgCost
	//
	// For options (15-16 fields):
	// Additional fields for expiry, strike, right

	// The actual position message format might vary based on version
	// Let's handle both formats (with and without some optional fields)
	if len(fields) < 13 {
		portfolioLogger.Errorf("Position message too short: %d fields", len(fields))
		return
	}

	// Parse contract details
	conID, _ := strconv.Atoi(fields[3])

	var positionSize, avgCost float64
	var contract Contract

	if len(fields) == 13 {
		// Stock format (13 fields)
		multiplier, _ := strconv.ParseFloat(fields[6], 64)
		if multiplier == 0 {
			multiplier = 1
		}

		contract = Contract{
			ConID:        conID,
			Symbol:       fields[4],
			SecType:      fields[5],
			Multiplier:   int(multiplier),
			Exchange:     fields[7],
			Currency:     fields[8],
			LocalSymbol:  fields[9],
			TradingClass: fields[10],
		}

		positionSize, _ = strconv.ParseFloat(fields[11], 64)
		avgCost, _ = strconv.ParseFloat(fields[12], 64)

	} else if len(fields) == 15 {
		// Options format (15 fields) - includes expiry, strike, right
		// Fields shift: expiry at 6, strike at 7, right at 8, multiplier at 9
		strike, _ := strconv.ParseFloat(fields[7], 64)
		multiplier, _ := strconv.Atoi(fields[9])
		if multiplier == 0 {
			multiplier = 100 // Default for options
		}

		contract = Contract{
			ConID:        conID,
			Symbol:       fields[4],
			SecType:      fields[5],
			Expiry:       fields[6],
			Strike:       strike,
			Right:        fields[8],
			Multiplier:   multiplier,
			Exchange:     fields[10],
			Currency:     fields[11],
			LocalSymbol:  fields[12],
			TradingClass: fields[13],
		}

		// Position at field 14, avgCost might be missing
		if fields[14] != "" {
			positionSize, _ = strconv.ParseFloat(fields[14], 64)
		}

	} else if len(fields) >= 16 {
		// The wire layout (EDecoder position v3): account, conId, symbol,
		// secType, lastTradeDate, strike, right, multiplier, exchange,
		// currency, localSymbol, tradingClass, position, avgCost. Every
		// secType carries the same slots; a stock leaves the multiplier
		// empty and is one unit, as the streaming updatePortfolio decoder
		// reads it. Only contractual types default to 100.
		strike, _ := strconv.ParseFloat(fields[7], 64)
		multiplier, _ := strconv.Atoi(fields[9])
		if multiplier == 0 {
			multiplier = 1
			if portfolioMultiplierIsContractual(fields[5]) {
				multiplier = 100
			}
		}

		contract = Contract{
			ConID:        conID,
			Symbol:       fields[4],
			SecType:      fields[5],
			Expiry:       fields[6],
			Strike:       strike,
			Right:        fields[8],
			Multiplier:   multiplier,
			Exchange:     fields[10],
			Currency:     fields[11],
			LocalSymbol:  fields[12],
			TradingClass: fields[13],
		}

		positionSize, _ = strconv.ParseFloat(fields[14], 64)
		avgCost, _ = strconv.ParseFloat(fields[15], 64)

	} else {
		portfolioLogger.Errorf("Unexpected position message format with %d fields", len(fields))
		return
	}

	c.portfolioProjectionMu.Lock()
	defer c.portfolioProjectionMu.Unlock()
	if !c.positionsSnapshotActive {
		// msgPosition belongs only to the singleton reqPositions stream. An
		// unsolicited/late row cannot mutate the streaming account-updates
		// authority or a completed one-shot result.
		return
	}
	key := cachedPositionKey(fields[2], contract)
	if positionSize == 0 {
		delete(c.positionsSnapshot, key)
		portfolioLogger.Debugf("Position closed: %s %s", fields[2], key)
		return
	}

	next := &RawPosition{
		Account:     fields[2],
		Contract:    contract,
		Position:    positionSize,
		AverageCost: avgCost,
	}
	if existing := c.positionsSnapshot[key]; existing != nil && existing.Contract.ConID == contract.ConID {
		next.Contract = mergeCachedPositionContract(existing.Contract, next.Contract)
		next.MarketPrice = existing.MarketPrice
		next.MarketValue = existing.MarketValue
		next.UnrealizedPNL = existing.UnrealizedPNL
		next.RealizedPNL = existing.RealizedPNL
	}
	c.positionsSnapshot[key] = next

	portfolioLogger.Debugf("Position: %s %s %.2f @ %.2f",
		fields[2], key, positionSize, avgCost)
}

// cachedPositionKey preserves exact account+contract identity whenever the
// broker supplies a positive ConID. Symbol-only keys caused same-symbol stock
// and futures contracts to overwrite each other before a consumer could apply
// its own scope checks. Descriptive fallbacks remain only for legacy
// zero-ConID rows.
func cachedPositionKey(account string, contract Contract) string {
	account = strings.ToUpper(strings.TrimSpace(account))
	secType := strings.ToUpper(strings.TrimSpace(contract.SecType))
	if contract.ConID > 0 {
		return fmt.Sprintf("%s|%s:%d", account, secType, contract.ConID)
	}
	if secType == "OPT" || secType == "FOP" {
		return fmt.Sprintf("%s|%s:%s_%s_%s%.0f", account, secType, contract.Symbol, contract.Expiry, contract.Right, contract.Strike)
	}
	return fmt.Sprintf("%s|%s:%s", account, secType, contract.Symbol)
}

func mergeCachedPositionContract(existing, incoming Contract) Contract {
	if incoming.Exchange == "" {
		incoming.Exchange = existing.Exchange
	}
	if incoming.PrimaryExch == "" {
		incoming.PrimaryExch = existing.PrimaryExch
	}
	if incoming.Currency == "" {
		incoming.Currency = existing.Currency
	}
	if incoming.LocalSymbol == "" {
		incoming.LocalSymbol = existing.LocalSymbol
	}
	if incoming.TradingClass == "" {
		incoming.TradingClass = existing.TradingClass
	}
	return incoming
}

func normalizedContractIdentity(contract Contract) Contract {
	contract.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	contract.SecType = strings.ToUpper(strings.TrimSpace(contract.SecType))
	contract.Expiry = strings.TrimSpace(contract.Expiry)
	contract.Right = strings.ToUpper(strings.TrimSpace(contract.Right))
	contract.Exchange = strings.ToUpper(strings.TrimSpace(contract.Exchange))
	contract.PrimaryExch = strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	contract.Currency = strings.ToUpper(strings.TrimSpace(contract.Currency))
	contract.LocalSymbol = strings.ToUpper(strings.TrimSpace(contract.LocalSymbol))
	contract.TradingClass = strings.ToUpper(strings.TrimSpace(contract.TradingClass))
	contract.SecIDType = strings.ToUpper(strings.TrimSpace(contract.SecIDType))
	contract.SecID = strings.TrimSpace(contract.SecID)
	return contract
}

// samePortfolioStructure intentionally excludes prices, cost basis, and PnL.
// Those values may tick frequently without changing which risk-bearing
// position the daemon is evaluating. Exact contract identity, route, account,
// and quantity are structural and must invalidate a captured evidence binding.
func samePortfolioStructure(existing, next *RawPosition) bool {
	if existing == nil || next == nil {
		return existing == next
	}
	return strings.EqualFold(strings.TrimSpace(existing.Account), strings.TrimSpace(next.Account)) &&
		existing.Position == next.Position &&
		sameContractIdentity(existing.Contract, next.Contract)
}

func sameContractIdentity(a, b Contract) bool {
	a = normalizedContractIdentity(a)
	b = normalizedContractIdentity(b)
	return reflect.DeepEqual(a, b)
}

func (c *Connection) lockEvidenceChange() func() {
	if c == nil || c.evidenceBarrier == nil {
		return func() {}
	}
	c.evidenceBarrier.RLock()
	return c.evidenceBarrier.RUnlock
}

// rlockPublication takes the publication read side for one inbound frame and
// returns its release. The lock order is publication, the inbound lease, then
// evidence: the reader takes this before inboundEpochMu, and no handler it
// calls may take it again, because a queued publication turns away a second
// read lock and the reader would then wait on itself.
func (c *Connection) rlockPublication() func() {
	if c == nil || c.publicationBarrier == nil {
		return func() {}
	}
	c.publicationBarrier.RLock()
	return c.publicationBarrier.RUnlock
}

func (c *Connection) lockBrokerScopeChange() func() {
	if c == nil {
		return func() {}
	}
	if c.publicationBarrier != nil {
		c.publicationBarrier.Lock()
	}
	if c.evidenceBarrier != nil {
		c.evidenceBarrier.RLock()
	}
	return func() {
		if c.evidenceBarrier != nil {
			c.evidenceBarrier.RUnlock()
		}
		if c.publicationBarrier != nil {
			c.publicationBarrier.Unlock()
		}
	}
}

// handleAccountSummary processes account summary updates from IBKR
func (c *Connection) handleAccountSummary(fields []string) {
	unlockEvidence := c.lockBrokerScopeChange()
	defer unlockEvidence()
	c.handleAccountSummaryUnderBrokerScopeLease(fields)
}

// handleAccountSummaryUnderBrokerScopeLease applies one summary row while the
// caller owns publication W and evidence R. The inbound dispatcher additionally
// owns the exact-generation read lease in publication-before-inbound order.
func (c *Connection) handleAccountSummaryUnderBrokerScopeLease(fields []string) {

	// Expected fields:
	// 0: msgID (63)
	// 1: version
	// 2: reqId
	// 3: account
	// 4: tag
	// 5: value
	// 6: currency

	if len(fields) < 7 {
		ibkrLogger.Warnf("[WARNING] Invalid account summary message: expected at least 7 fields, got %d", len(fields))
		return
	}

	tag := fields[4]
	value := fields[5]
	currency := fields[6]
	account := strings.TrimSpace(fields[3])

	reqID, reqIDErr := strconv.Atoi(strings.TrimSpace(fields[2]))

	// A registered one-shot is an account-scoped authority read. Keep it
	// isolated from the shared streaming cache, and reject the whole row set
	// if any concrete row names an account the login does not manage (a
	// managed sibling's rows are dropped). IBKR labels every
	// $LEDGER:ALL row as Account=All, including fields this client does not
	// model. Admit only the typed currency fields and ignore the other aggregate
	// rows; none of them may enter or invalidate the account-scoped snapshot.
	c.accountMu.Lock()
	key := tag
	if currency != "" && currency != "BASE" {
		key = fmt.Sprintf("%s_%s", tag, currency)
	}
	if reqIDErr == nil {
		if epoch, retired := c.retiredSummaryProbes[reqID]; retired && epoch == c.BrokerSessionEpoch() {
			c.accountMu.Unlock()
			return
		}
		if snap := c.summarySnapshots[reqID]; snap != nil {
			// End freezes this request even if its waiter has not yet run.
			// Continuing subscription updates must not rewrite the cutoff.
			select {
			case <-snap.done:
				c.accountMu.Unlock()
				return
			default:
			}
			disposition := accountSummaryRequestRowDisposition(account, tag, currency, snap.expectedAccount, c.managedAccounts)
			observeAccountSettlementRow(&snap.settlementObservation, account, tag, value, currency, snap.expectedAccount, c.managedAccounts)
			if snap.scopeConflict || disposition == accountSummaryRowReject {
				snap.scopeConflict = true
				c.accountMu.Unlock()
				return
			}
			if snap.diagnosticOnly {
				c.accountMu.Unlock()
				return
			}
			if disposition == accountSummaryRowIgnore {
				c.accountMu.Unlock()
				return
			}
			if disposition == accountSummaryRowAcceptLedger {
				// Ledger rows live in their own key namespace so a base-currency
				// slice can never overwrite the same-named account-level total
				// (or be overwritten by it) depending on wire arrival order.
				// One destination, two ways a row proves ledger origin — the
				// Account=All inference and 10.47's own "$LEDGER-" wire label —
				// and both store the canonical bare field name, so the parse
				// side sees a single shape. Admission guarantees a concrete
				// non-BASE ledger currency here, so the suffix always exists.
				field, _ := splitGatewayLedgerTag(tag)
				key = fmt.Sprintf("%s%s_%s", accountSummaryLedgerKeyPrefix, field, currency)
			}
			snap.observedRows++
			snap.values[key] = value
			c.accountMu.Unlock()
			return
		}
	}

	field, wirePrefixed := splitGatewayLedgerTag(tag)
	if strings.HasPrefix(tag, accountSummaryLedgerKeyPrefix) || strings.ContainsRune(tag, '_') || (wirePrefixed && (!currencyLedgerField(field) || !concreteAccountSummaryLedgerCurrency(currency))) {
		c.accountMu.Unlock()
		return
	}

	// Unregistered account-summary traffic is context only. It may seed a
	// single-account session, but a foreign concrete row can never overwrite
	// the account-bound shared cache.
	//
	// A login carrying several accounts is never seeded from this path. Its
	// c.account is the managedAccounts aggregate, which is not a concrete code,
	// so the guard below used to fall through and adopt whichever account the
	// row named — routinely the unpinned sibling, because reqAccountSummary is
	// issued with group "All" and awaitAccountSummarySnapshot deregisters on
	// timeout while the reply is still outstanding. One such row rebound the
	// session identity for the rest of the socket generation, which
	// accountMismatchesConnected then read as a configured-vs-connected
	// divergence and refused every broker write. The aggregate is the state
	// that check is designed for; leaving it in place is what keeps the pin
	// recognized as one of its members.
	incoming, incomingOK := newAccountCode(account)
	bound, boundOK := newAccountCode(c.account)
	if !incomingOK || (boundOK && !bound.equal(incoming)) {
		c.accountMu.Unlock()
		return
	}
	if !boundOK {
		if newManagedAccountSet(c.managedAccounts).multiAccount() {
			c.accountMu.Unlock()
			return
		}
		c.account = account
	}
	c.accountSummary[key] = value
	c.accountMu.Unlock()

	// Log important values
	switch tag {
	case "NetLiquidation", "BuyingPower", "TotalCashValue", "GrossPositionValue":
		portfolioLogger.Debugf("%s: %s %s", tag, value, currency)
	}
}

type accountSummaryRowDisposition uint8

const (
	accountSummaryRowReject accountSummaryRowDisposition = iota
	accountSummaryRowAccept
	// accountSummaryRowAcceptLedger admits a row through the Account=All
	// $LEDGER arm. It is stored under the ledger key namespace: the gateway
	// reuses account-level tag names (UnrealizedPnL, RealizedPnL) for every
	// held currency's ledger slice, so under a shared key the account total
	// and the base-currency slice would overwrite each other in wire-arrival
	// order. The namespace keeps `tag_currency` single-origin.
	accountSummaryRowAcceptLedger
	accountSummaryRowIgnore
)

// accountSummaryRequestRowDisposition admits ordinary rows only from the
// expected concrete account. managed is the login's managedAccounts list, which
// decides what the other rows mean. For Account=All, it accepts only typed
// ledger fields and ignores every unmodeled aggregate field. Unregistered
// traffic never calls this helper and cannot seed the streaming cache through
// it.
func accountSummaryRequestRowDisposition(account, tag, currency, expectedAccount string, managed []string) accountSummaryRowDisposition {
	expectedAccount = strings.TrimSpace(expectedAccount)
	if !accountCodeConcrete(expectedAccount) {
		return accountSummaryRowReject
	}
	// Gateway 10.47's wire prefix is the gateway's own statement of ledger
	// origin. Strip it BEFORE the closed-field check: matched the other way
	// round, every prefixed ledger row fails the allowlist and is dropped
	// silently, which on an affected desk erases the whole per-currency
	// ledger with no error.
	field, wirePrefixed := splitGatewayLedgerTag(tag)
	ledgerRow := currencyLedgerField(field) && concreteAccountSummaryLedgerCurrency(currency)
	account = strings.TrimSpace(account)
	if accountCodeConcrete(account) {
		if strings.EqualFold(account, expectedAccount) {
			// Internal storage keys are generated after wire admission. A raw
			// callback cannot assert that provenance by naming the namespace.
			if strings.HasPrefix(tag, accountSummaryLedgerKeyPrefix) || strings.ContainsRune(tag, '_') || (wirePrefixed && !ledgerRow) {
				return accountSummaryRowIgnore
			}
			if wirePrefixed && ledgerRow {
				// The gateway labeled the row a ledger slice and named the
				// pinned account: ledger namespace, fully attributed.
				return accountSummaryRowAcceptLedger
			}
			return accountSummaryRowAccept
		}
		// reqAccountSummary is issued with group "All", so a login carrying
		// several accounts answers with every one of them. A recognized
		// managedAccounts sibling is that expected traffic, not evidence the
		// read was misrouted: drop the row and let the pinned account's own
		// rows complete the snapshot. An account the login does not manage
		// still rejects the whole set.
		if code, ok := newAccountCode(account); ok && newManagedAccountSet(managed).contains(code) {
			return accountSummaryRowIgnore
		}
		return accountSummaryRowReject
	}
	if !strings.EqualFold(account, "All") {
		return accountSummaryRowReject
	}
	// An aggregate-labeled ledger row carries no account of its own. On a
	// single-account login that is unambiguous; on a multi-account login it
	// cannot be attributed to the pinned account, and admitting it would report
	// a sibling's currency exposure as the pinned account's — wire-prefixed
	// rows are withheld exactly like their bare twins.
	// SettledCash is also explicitly requested as an account total. An
	// unprefixed Account=All callback does not prove native currency scope,
	// even on a single-account login. Only the broker ledger prefix proves it.
	managedSet := newManagedAccountSet(managed)
	if ledgerRow && (!accountLevelBareTag(field) || wirePrefixed) && len(managed) == 1 && len(managedSet) == 1 && managedSet.contains(accountCode(expectedAccount)) {
		return accountSummaryRowAcceptLedger
	}
	return accountSummaryRowIgnore
}

func concreteAccountSummaryLedgerCurrency(currency string) bool {
	if len(currency) != 3 || currency == "BASE" {
		return false
	}
	for i := range len(currency) {
		if currency[i] < 'A' || currency[i] > 'Z' {
			return false
		}
	}
	return true
}

// handlePortfolioValue handles portfolio position updates (from reqAccountUpdates)
func (c *Connection) handlePortfolioValue(fields []string) {
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	// Expected fields for msgPortfolioValue (7):
	// 0: msgID
	// 1: version
	// 2: contract.conId
	// 3: contract.symbol
	// 4: contract.secType
	// 5: contract.expiry
	// 6: contract.strike
	// 7: contract.right
	// 8: contract.multiplier
	// 9: contract.primaryExchange
	// 10: contract.currency
	// 11: contract.localSymbol
	// 12: contract.tradingClass
	// 13: position
	// 14: marketPrice
	// 15: marketValue
	// 16: averageCost
	// 17: unrealizedPNL
	// 18: realizedPNL
	// 19: accountName

	if len(fields) < 20 {
		ibkrLogger.Warnf("[WARNING] Invalid portfolio value message: expected at least 20 fields, got %d", len(fields))
		c.portfolioProjectionMu.Lock()
		c.invalidatePortfolioGeneration(time.Now().UTC())
		c.portfolioProjectionMu.Unlock()
		return
	}
	c.portfolioProjectionMu.Lock()
	defer c.portfolioProjectionMu.Unlock()
	if !c.acceptPortfolioAccountFrame(fields[19], time.Now().UTC()) {
		c.portfolioWire.rowsDropped.Add(1)
		return
	}
	c.portfolioWire.rowsAccepted.Add(1)

	// A malformed row invalidates the whole staged generation. Treating a bad
	// position as zero would silently delete a held row and could establish a
	// false all-clear at accountDownloadEnd.
	conID, conIDErr := strconv.Atoi(strings.TrimSpace(fields[2]))
	secType := strings.ToUpper(strings.TrimSpace(fields[4]))
	strikeRaw := strings.TrimSpace(fields[6])
	strike := 0.0
	var strikeErr error
	if strikeRaw != "" {
		strike, strikeErr = strconv.ParseFloat(strikeRaw, 64)
	}
	multiplierRaw := strings.TrimSpace(fields[8])
	multiplier := 1
	var multiplierErr error
	if multiplierRaw != "" {
		multiplier, multiplierErr = strconv.Atoi(multiplierRaw)
	}
	// IB omits multiplier — or encodes it as zero — on every frame whose
	// contract has no real multiplier: stocks, cash, bonds, bills, funds and
	// CFDs. One unit is the correct normalization for all of them, and the
	// downstream renderers already treat the field that way. Derivatives do
	// carry a real multiplier, so normalizing theirs to 1 would understate
	// the row; they still require an explicit positive value, and options
	// need an explicit strike.
	derivativeIdentity := secType == "OPT" || secType == "FOP" || secType == "WAR"
	requiresDerivativeTerms := secType == "OPT" || secType == "FOP"
	right := strings.ToUpper(strings.TrimSpace(fields[7]))
	requiresMultiplier := portfolioMultiplierIsContractual(secType)
	if !requiresMultiplier && multiplierErr == nil && multiplier == 0 {
		multiplier = 1
	}
	position, positionErr := strconv.ParseFloat(strings.TrimSpace(fields[13]), 64)
	marketPrice, marketPriceErr := strconv.ParseFloat(strings.TrimSpace(fields[14]), 64)
	marketValue, marketValueErr := strconv.ParseFloat(strings.TrimSpace(fields[15]), 64)
	averageCost, averageCostErr := strconv.ParseFloat(strings.TrimSpace(fields[16]), 64)
	unrealizedPNL, unrealizedPNLErr := strconv.ParseFloat(strings.TrimSpace(fields[17]), 64)
	realizedPNL, realizedPNLErr := strconv.ParseFloat(strings.TrimSpace(fields[18]), 64)
	if conIDErr != nil || conID <= 0 || strings.TrimSpace(fields[3]) == "" || secType == "" ||
		strikeErr != nil || !finiteFloat(strike) || (derivativeIdentity && strikeRaw == "") ||
		(requiresDerivativeTerms && (strings.TrimSpace(fields[5]) == "" || (right != "C" && right != "P"))) ||
		multiplierErr != nil || multiplier <= 0 || (requiresMultiplier && multiplierRaw == "") ||
		positionErr != nil || !finiteFloat(position) || marketPriceErr != nil || !finiteFloat(marketPrice) ||
		marketValueErr != nil || !finiteFloat(marketValue) || averageCostErr != nil || !finiteFloat(averageCost) ||
		unrealizedPNLErr != nil || !finiteFloat(unrealizedPNL) || realizedPNLErr != nil || !finiteFloat(realizedPNL) {
		c.invalidatePortfolioGeneration(time.Now().UTC())
		portfolioLogger.Warnf("Portfolio generation contained a malformed required field; generation discarded")
		return
	}

	contract := Contract{
		ConID:        conID,
		Symbol:       fields[3],
		SecType:      fields[4],
		Expiry:       fields[5],
		Strike:       strike,
		Right:        fields[7],
		Multiplier:   multiplier,
		PrimaryExch:  fields[9],
		Currency:     fields[10],
		LocalSymbol:  fields[11],
		TradingClass: fields[12],
	}

	key := cachedPositionKey(fields[19], contract)
	target := c.positions
	if c.portfolioStagingActive {
		target = c.portfolioStaging
	}
	if position == 0 {
		if c.portfolioStagingActive {
			delete(target, key)
		} else {
			c.positionsMu.Lock()
			_, changed := target[key]
			delete(target, key)
			if changed {
				c.advancePortfolioProjectionGeneration()
			}
			c.positionsMu.Unlock()
		}
		portfolioLogger.Debugf("Position closed: %s", key)
		return
	}

	next := &RawPosition{
		Account:       fields[19],
		ValuationAt:   time.Now().UTC(),
		Contract:      contract,
		Position:      position,
		MarketPrice:   marketPrice,
		MarketValue:   marketValue,
		AverageCost:   averageCost,
		UnrealizedPNL: unrealizedPNL,
		RealizedPNL:   realizedPNL,
	}
	if c.portfolioStagingActive {
		if existing := target[key]; existing != nil && existing.Contract.ConID == contract.ConID {
			next.Contract = mergeCachedPositionContract(existing.Contract, next.Contract)
		}
		target[key] = next
		c.retryShortPortfolioDownloadLocked(next.ValuationAt)
	} else {
		c.positionsMu.Lock()
		existing := target[key]
		if existing != nil && existing.Contract.ConID == contract.ConID {
			next.Contract = mergeCachedPositionContract(existing.Contract, next.Contract)
		}
		structuralChange := !samePortfolioStructure(existing, next)
		target[key] = next
		if structuralChange {
			c.advancePortfolioProjectionGeneration()
		}
		c.positionsMu.Unlock()
	}

	// Seed the option contract cache from portfolio data so SubscribeOption
	// can skip the reqContractData round-trip for held options. msgPortfolioValue
	// carries the full contract spec including ConID; resolveOptionContract
	// will hit this cache on the next call. Without this seed, every held
	// option leg pays a 5 s × N-exchange-attempts penalty on cold cache,
	// blowing the positions deadline before the Greeks tick can be captured.
	//
	// Note: msgPortfolioValue field 9 is *primaryExchange* (not Exchange).
	// We retain that distinction in the cached position and feed it into the
	// option contract cache; an actual exchange route may be merged from the
	// exact Position stream when it names the same ConID. We never fabricate
	// SMART from a primary listing venue.
	//
	// SubscribeOption initialises Exchange="SMART" for option contracts,
	// and applyContractDetailLite only overwrites Exchange if the cache
	// has a non-empty value, so leaving Exchange="" preserves the SMART
	// default the gateway expects for option market-data subscriptions.
	if contract.SecType == "OPT" && conID != 0 {
		cacheKey := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
		detail := ContractDetailsLite{
			Symbol:       contract.Symbol,
			SecType:      contract.SecType,
			Expiry:       contract.Expiry,
			Strike:       contract.Strike,
			Right:        contract.Right,
			Exchange:     "",
			PrimaryExch:  contract.PrimaryExch,
			ConID:        conID,
			LocalSymbol:  contract.LocalSymbol,
			TradingClass: contract.TradingClass,
		}
		c.optionContractMu.Lock()
		c.optionContractCache[cacheKey] = detail
		c.optionContractMu.Unlock()
	}

	portfolioLogger.Debugf("Updated: %s %.2f @ %.2f, PnL: %.2f",
		key, position, marketPrice, unrealizedPNL)
}

// portfolioMultiplierIsContractual reports whether a portfolio frame's
// secType names a contract that actually carries a multiplier. Only these
// may fail the generation for a missing or zero one: every other secType
// normalizes to a single unit, and treating an absent bond or bill
// multiplier as corruption discards the whole staged download over a row
// IB never intended to carry the field.
func portfolioMultiplierIsContractual(secType string) bool {
	switch secType {
	case "OPT", "FOP", "WAR", "FUT":
		return true
	}
	return false
}

// managedAccountMember reports whether account is one of the codes the
// gateway listed in msgManagedAccts. One TWS login can hold several
// unlinked accounts, and account updates can stream all of them.
func (c *Connection) managedAccountMember(account string) bool {
	account = strings.TrimSpace(account)
	if !accountCodeConcrete(account) {
		return false
	}
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	return slices.ContainsFunc(c.managedAccounts, func(managed string) bool {
		return strings.EqualFold(managed, account)
	})
}

// portfolioStreamAccount returns the concrete account the account-updates
// stream is bound to, or "" when no account-scoped subscribe has landed.
func (c *Connection) portfolioStreamAccount() string {
	c.portfolioHealthMu.RLock()
	defer c.portfolioHealthMu.RUnlock()
	bound := strings.TrimSpace(c.portfolioHealth.Account)
	if !accountCodeConcrete(bound) {
		return ""
	}
	return bound
}

func (c *Connection) acceptPortfolioAccountFrame(account string, observedAt time.Time) bool {
	account = strings.TrimSpace(account)
	// Snapshot the managed list before taking portfolioHealthMu: no path in
	// this file nests the two locks, and this keeps it that way.
	sibling := c.managedAccountMember(account)
	c.portfolioHealthMu.Lock()
	defer c.portfolioHealthMu.Unlock()
	if !c.portfolioHealth.ScopeConflictAt.IsZero() || !c.portfolioHealth.InvalidPayloadAt.IsZero() {
		return false
	}
	if !accountCodeConcrete(account) {
		c.latchPortfolioScopeConflictLocked(observedAt)
		return false
	}
	bound := strings.TrimSpace(c.portfolioHealth.Account)
	if accountCodeConcrete(bound) {
		if strings.EqualFold(account, bound) {
			return true
		}
		if sibling {
			// Steady state for an unlinked multi-account login: drop the row
			// and leave the stream healthy for the bound account.
			portfolioLogger.Debugf("Dropping portfolio frame for sibling managed account")
			return false
		}
		c.latchPortfolioScopeConflictLocked(observedAt)
		return false
	}
	c.portfolioHealth.Account = account
	return true
}

func (c *Connection) completePortfolioDownload(account string, completedAt time.Time) bool {
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.portfolioProjectionMu.Lock()
	defer c.portfolioProjectionMu.Unlock()
	account = strings.TrimSpace(account)
	sibling := c.managedAccountMember(account)
	accountValues := c.GetAccountSummary()
	c.portfolioHealthMu.Lock()
	defer c.portfolioHealthMu.Unlock()
	if !c.portfolioHealth.ScopeConflictAt.IsZero() || !c.portfolioHealth.InvalidPayloadAt.IsZero() {
		c.portfolioStaging = nil
		c.portfolioStagingActive = false
		return false
	}
	if !accountCodeConcrete(account) {
		c.latchPortfolioScopeConflictLocked(completedAt)
		c.portfolioStaging = nil
		c.portfolioStagingActive = false
		return false
	}
	bound := strings.TrimSpace(c.portfolioHealth.Account)
	if accountCodeConcrete(bound) && !strings.EqualFold(account, bound) {
		if sibling {
			// A sibling account's end marker says nothing about the bound
			// account's download, which may still be staging.
			return false
		}
		c.latchPortfolioScopeConflictLocked(completedAt)
		c.portfolioStaging = nil
		c.portfolioStagingActive = false
		return false
	}
	if !accountCodeConcrete(bound) && accountCodeConcrete(account) {
		c.portfolioHealth.Account = account
	}
	if !c.portfolioStagingActive {
		return false
	}
	if coverage, short := portfolioGenerationShort(c.portfolioStaging, accountValues, c.config.FXRateToBase); short {
		if c.portfolioHealth.DownloadShortAt.IsZero() {
			portfolioLogger.Warnf("Portfolio download ended with rows covering %.0f%% of gross position value; holding the book as not current until it is complete", coverage*100)
		}
		c.portfolioHealth.DownloadShortAt = completedAt.UTC()
		return false
	}
	c.publishPortfolioStagingLocked(completedAt)
	return true
}

// publishPortfolioStagingLocked atomically replaces the published rows with a
// complete staged generation. It is called with portfolioProjectionMu and
// portfolioHealthMu held.
func (c *Connection) publishPortfolioStagingLocked(completedAt time.Time) {
	next := make(map[string]*RawPosition, len(c.portfolioStaging))
	maps.Copy(next, c.portfolioStaging)
	c.positionsMu.Lock()
	c.positions = next
	c.positionsMu.Unlock()
	c.portfolioStaging = nil
	c.portfolioStagingActive = false
	c.portfolioHealth.InitialCompletedAt = completedAt.UTC()
	c.portfolioHealth.DownloadShortAt = time.Time{}
	c.advancePortfolioProjectionGenerationLocked()
}

// retryShortPortfolioDownloadLocked publishes a staged generation whose end
// marker already arrived once late rows make it foot. It is called with
// portfolioProjectionMu held and portfolioHealthMu released.
func (c *Connection) retryShortPortfolioDownloadLocked(observedAt time.Time) {
	c.portfolioHealthMu.RLock()
	pending := c.portfolioStagingActive && !c.portfolioHealth.DownloadShortAt.IsZero()
	c.portfolioHealthMu.RUnlock()
	if !pending {
		return
	}
	accountValues := c.GetAccountSummary()
	c.portfolioHealthMu.Lock()
	defer c.portfolioHealthMu.Unlock()
	if _, short := portfolioGenerationShort(c.portfolioStaging, accountValues, c.config.FXRateToBase); short {
		return
	}
	portfolioLogger.Warnf("Portfolio download now accounts for gross position value; the book is current")
	c.publishPortfolioStagingLocked(observedAt)
}

// latchPortfolioScopeConflictLocked is called with portfolioHealthMu held.
// It warns once per conflict rather than per frame: a conflicted stream keeps
// receiving rows at the account-update cadence until a resubscribe lands.
func (c *Connection) latchPortfolioScopeConflictLocked(observedAt time.Time) {
	changed := c.portfolioHealth.ScopeConflictAt.IsZero()
	if changed {
		portfolioLogger.Warnf("Portfolio stream named an account outside this login; stream health is unavailable until resubscribe")
	}
	c.portfolioHealth.RequestedAt = time.Time{}
	c.portfolioHealth.InitialCompletedAt = time.Time{}
	c.portfolioHealth.LastUpdateAt = time.Time{}
	c.portfolioHealth.DownloadShortAt = time.Time{}
	c.portfolioHealth.ScopeConflictAt = observedAt.UTC()
	if changed {
		c.advancePortfolioProjectionGenerationLocked()
	}
}

func finiteFloat(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

// invalidatePortfolioGeneration is called with portfolioProjectionMu held.
// It retains the last published rows only as context while ensuring neither a
// later end marker nor heartbeat can make the malformed generation current.
func (c *Connection) invalidatePortfolioGeneration(observedAt time.Time) {
	c.portfolioHealthMu.Lock()
	changed := c.portfolioHealth.InvalidPayloadAt.IsZero()
	c.portfolioHealth.RequestedAt = time.Time{}
	c.portfolioHealth.InitialCompletedAt = time.Time{}
	c.portfolioHealth.LastUpdateAt = time.Time{}
	c.portfolioHealth.DownloadShortAt = time.Time{}
	c.portfolioHealth.InvalidPayloadAt = observedAt.UTC()
	if changed {
		c.advancePortfolioProjectionGenerationLocked()
	}
	c.portfolioHealthMu.Unlock()
	c.portfolioStaging = nil
	c.portfolioStagingActive = false
}

func (c *Connection) resetPortfolioStreamHealth(account string, requestedAt time.Time) {
	if c.displayChanged != nil {
		defer c.displayChanged()
	}
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.resetPortfolioStreamHealthUnderEvidence(account, requestedAt)
}

// resetPortfolioStreamHealthUnderEvidence is used by epoch-bound dispatch,
// which already owns the evidence barrier after pacing.
func (c *Connection) resetPortfolioStreamHealthUnderEvidence(account string, requestedAt time.Time) {
	c.portfolioProjectionMu.Lock()
	defer c.portfolioProjectionMu.Unlock()
	c.portfolioHealthMu.Lock()
	generation := c.portfolioHealth.ProjectionGeneration
	c.portfolioHealth = PortfolioStreamHealth{Account: strings.TrimSpace(account), RequestedAt: requestedAt.UTC(), ProjectionGeneration: generation}
	c.advancePortfolioProjectionGenerationLocked()
	c.portfolioHealthMu.Unlock()
	c.portfolioStaging = make(map[string]*RawPosition)
	c.accountMu.Lock()
	c.accountStreamReceipt = accountStreamReceipt{account: strings.TrimSpace(account), epoch: c.BrokerSessionEpoch(), requestedAt: requestedAt.UTC()}
	c.accountMu.Unlock()
	c.portfolioStagingActive = true
}

func (c *Connection) advancePortfolioProjectionGeneration() {
	c.portfolioHealthMu.Lock()
	c.advancePortfolioProjectionGenerationLocked()
	c.portfolioHealthMu.Unlock()
}

func (c *Connection) advancePortfolioProjectionGenerationLocked() {
	c.portfolioHealth.ProjectionGeneration++
}

// handleAccountValue handles account value updates (from reqAccountUpdates)
func (c *Connection) handleAccountValue(fields []string) {
	// Expected fields for msgAcctValue (6):
	// 0: msgID
	// 1: version
	// 2: key (e.g., "NetLiquidation", "BuyingPower")
	// 3: value
	// 4: currency
	// 5: accountName

	if len(fields) < 6 {
		ibkrLogger.Warnf("[WARNING] Invalid account value message: expected at least 6 fields, got %d", len(fields))
		return
	}

	key := fields[2]
	value := fields[3]
	currency := fields[4]
	account := strings.TrimSpace(fields[5])

	// Streaming account-value rows carry the account they belong to.
	// TWS shares the account-updates service across API clients and streams
	// every account of a multi-account login over the one subscription, so a
	// displaced or sibling batch lands here as steady state; merging it
	// blindly clobbers the bound account's values in the shared map
	// (issue #12). Drop rows naming a different concrete account; rows with
	// an empty or aggregate account name pass through because single-account
	// logins may omit the code.
	//
	// The subscription's bound account is authoritative. c.account holds the
	// raw managedAccounts value, which is a comma-separated list for a
	// multi-account login and therefore never concrete — comparing against it
	// alone disabled this guard for exactly the logins that need it most
	// (issue #14: a sibling's zeroed batch and its JOINT AccountType
	// overwrote the pinned account's summary).
	bound := c.portfolioStreamAccount()
	c.accountMu.Lock()
	if !accountCodeConcrete(bound) {
		bound = strings.TrimSpace(c.account)
	}
	if accountCodeConcrete(account) && accountCodeConcrete(bound) && !strings.EqualFold(account, bound) {
		c.accountMu.Unlock()
		portfolioLogger.Debugf("Dropping %s update for foreign account %s (bound %s)", key, account, bound)
		return
	}
	mapKey := key
	if currency != "" && currency != "BASE" {
		mapKey = fmt.Sprintf("%s_%s", key, currency)
	}
	c.accountSummary[mapKey] = value
	if accountCodeConcrete(account) && strings.EqualFold(account, bound) {
		c.observeAccountStreamValueLocked(account, key, value, currency, time.Now().UTC())
		if c.displayAccount != account {
			c.displayAccount = account
			c.displayAccountValues = map[string]string{}
			c.accountValueTimes = map[string]time.Time{}
		}
		c.displayAccountValues[mapKey] = value
		c.accountValueTimes[mapKey] = time.Now().UTC()
	}
	c.accountMu.Unlock()

	// Log important values
	switch key {
	case "NetLiquidation", "BuyingPower", "TotalCashValue", "UnrealizedPnL", "RealizedPnL":
		portfolioLogger.Debugf("%s: %s %s", key, value, currency)
	}
}

func (c *Connection) dispatchStaleSystemNotice(fields []string, epoch uint64) {
	if len(fields) < 2 {
		return
	}
	note, err := parseSystemNotificationPayload([]byte(fields[1]))
	if err != nil {
		return
	}
	// Alias and recovery state belong to the current epoch. The exact-origin
	// Connector handler may use the numeric ID only to publish a stale order
	// receipt and latch uncertainty; it must reject all other mutations.
	c.dispatchSystemNotice(note, reqAliasEntry{}, epoch)
}

func (c *Connection) handleSystemNotificationAtEpoch(fields []string, epoch uint64) func() {
	if len(fields) < 2 {
		ibkrLogger.Warnf("[IBKR cid=%d] System notice: missing payload", c.config.ClientID)
		return nil
	}

	note, err := parseSystemNotificationPayload([]byte(fields[1]))
	if err != nil {
		ibkrLogger.Warnf("[IBKR cid=%d] System notice decode error: %v", c.config.ClientID, err)
		return nil
	}

	if note.code == 100 && epoch == c.BrokerSessionEpoch() && c.rateLimiter != nil {
		c.rateLimiter.recordRateLimitError()
	}

	scope := "global"
	symbolAlias := ""
	aliasEntry := reqAliasEntry{}
	if note.tickerID >= 0 {
		if entry, ok := c.lookupReqAlias(int(note.tickerID)); ok {
			aliasEntry = entry
			symbolAlias = entry.symbol
			if symbolAlias != "" {
				label := symbolAlias
				if entry.secType == "CASH" && entry.currency != "" {
					// A pair's symbol is only its base currency.
					label += "." + entry.currency
				}
				if entry.secType != "" {
					label += " " + entry.secType
				}
				scope = fmt.Sprintf("reqID=%d (%s)", note.tickerID, label)
			} else {
				scope = fmt.Sprintf("reqID=%d", note.tickerID)
			}
		} else {
			scope = fmt.Sprintf("reqID=%d", note.tickerID)
		}
	}

	codeLabel := fmt.Sprintf("code=%d", note.code)
	if desc := getErrorDescription(note.code); desc != "" && !strings.Contains(note.message, desc) {
		codeLabel = fmt.Sprintf("code=%d (%s)", note.code, desc)
	}

	// Treat documented market-data error codes (300-399) as warnings so they
	// surface even when operators run with log level set to info.
	shouldWarn := note.code == 200 || (note.code >= 300 && note.code < 400 && note.code != 366)
	if !shouldWarn {
		msgLower := strings.ToLower(note.message)
		// For non-cataloged codes, fall back to a substring check; this keeps
		// unexpected notices containing "error" from being silently downgraded.
		shouldWarn = strings.Contains(msgLower, "error")
	}
	// Definition-missing on derivative/probe requests is routine, not a
	// warning: option fan-outs subscribe secDefOptParams strike supersets
	// where some (expiry, strike, right) triples are unlisted (gamma counts
	// these as contract_missing_legs), and FX resolution quotes both pair
	// directions when only one is listed (the fx cache absorbs the miss).
	// The requester classifies the rejection either way, so the wire echo
	// is debug-grade. Known-conID STK and alias-less requests keep the WARN
	// trail — that is the signal for dead symbols; symbol-only stock lookups
	// are discovery misses (below).
	//
	// 2129 is a fixed per-request disclaimer for indicative-valuation products,
	// not an event: the gateway repeats it verbatim for every reqMktData on
	// such a name, and one held defunct stock emitted 21,633 of them into a
	// single log generation. What it reports is already on the position row as
	// stale/zero-value warnings, so the wire echo is debug-grade.
	indicativeDisclaimer := note.code == 2129
	definitionProbe := note.code == 200 && (aliasEntry.secType == "OPT" || aliasEntry.secType == "CASH")
	// A symbol-only stock lookup that IBKR cannot resolve is a discovery miss
	// (screen candidates, warrants and units among them: 37 lines on the
	// morning of 2026-10-04); the requester already classifies it. Only a
	// known conID that stops resolving is an operator-grade warning.
	symbolLookupMiss := note.code == 200 && aliasEntry.secType == "STK" && aliasEntry.conID == 0 && aliasEntry.symbol != ""
	// A requester that marked its context records the verdict itself.
	classifiedMiss := note.code == 200 && aliasEntry.callerClassifiesMiss
	upperMsg := strings.ToUpper(note.message)
	// Echoes of the connector's own actions carry no new information: 300
	// answers a cancel for a ticker the gateway no longer holds (1,690 lines
	// on 2026-10-02 while TWS was connected but not serving), and 162 "query
	// cancelled" acknowledges the cancel the requester sent on its own
	// timeout, which the requester has already reported. 162 "no data" is
	// a verdict the requester records per contract.
	noticeCtx := c.noticeLogContextSnapshot()
	cancelEcho := note.code == 300
	if cancelEcho && noticeCtx.backendLinkDown != nil && noticeCtx.backendLinkDown() {
		// Counted for the backend-restore bookend, which attributes them to
		// the break; echoes outside one stay in debug uncounted.
		c.suppressedCancelEchoes.Add(1)
	}
	// A code 200 inside a backend-link outage, or within its restore settle,
	// is a dependent of the outage the connector announced once (1100/2110):
	// a dozen IND, FUT and BILL misses warned within 5 s of each loss on
	// 2026-10-12. Outside an outage a code 200 for a known conID keeps its
	// warning: that is a stale identity, not an echo.
	// Owner instruction (Oliver, in chat, 2026-10-13 09:04 CEST): dependents
	// of an owned outage log through the owner.
	outageMiss := note.code == 200 && noticeCtx.backendLinkUnsettled != nil && noticeCtx.backendLinkUnsettled()
	if outageMiss && noticeCtx.backendLinkDown != nil && noticeCtx.backendLinkDown() {
		c.suppressedDefinitionMisses.Add(1)
	}
	queryCancelled := note.code == 162 && strings.Contains(upperMsg, "QUERY CANCELLED")
	noDataVerdict := note.code == 162 && strings.Contains(upperMsg, "NO DATA")
	// A 162 refusal for want of a market data permission reaches its
	// requester as a not_entitled failure, which the requester records and
	// flags once; the echo of every repeat would warn again.
	notEntitledVerdict := note.code == 162 && classifyHistoricalRequestFailure(&HistoricalRequestError{Code: note.code, Message: note.message}) == HistoricalFailureNotEntitled
	// Repeat probes of an entitlement gap the connector has warned about
	// once are informational.
	repeatGap := note.code == 354 && noticeCtx.knownEntitlementGap != nil && noticeCtx.knownEntitlementGap(int(note.tickerID), aliasEntry)
	parserMisalign := noticeSignalsParserMisalignment(note.code, note.message)
	context := ""
	if parserMisalign {
		context = c.parserContext(symbolAlias)
	}

	msgText := note.message
	if context != "" {
		msgText = fmt.Sprintf("%s | frame=%s", msgText, context)
	}
	if note.code == 326 {
		c.setClientIDInUseErrorAtEpoch(epoch, note.message)
	}

	if note.timestamp.IsZero() {
		format := "[IBKR cid=%d] System notice %s %s: %s"
		args := []any{c.config.ClientID, scope, codeLabel, msgText}
		switch {
		case parserMisalign:
			ibkrLogger.Errorf(format, args...)
		case definitionProbe, indicativeDisclaimer, cancelEcho, queryCancelled, outageMiss:
			ibkrLogger.Debugf(format, args...)
		case repeatGap:
			ibkrLogger.Infof(format+" (known entitlement gap; repeat probe)", args...)
		case classifiedMiss, notEntitledVerdict:
			ibkrLogger.Infof(format+" (the requester records this verdict)", args...)
		case symbolLookupMiss:
			ibkrLogger.Infof(format+" (symbol-only lookup; the requester classifies the miss)", args...)
		case noDataVerdict:
			ibkrLogger.Infof(format, args...)
		case shouldWarn:
			ibkrLogger.Warnf(format, args...)
		default:
			ibkrLogger.Infof(format, args...)
		}
		return c.dispatchSystemNotice(note, aliasEntry, epoch)
	}

	format := "[IBKR cid=%d] System notice %s %s @ %s: %s"
	args := []any{c.config.ClientID, scope, codeLabel, note.timestamp.UTC().Format(time.RFC3339), msgText}
	switch {
	case parserMisalign:
		ibkrLogger.Errorf(format, args...)
	case definitionProbe, cancelEcho, queryCancelled, outageMiss:
		ibkrLogger.Debugf(format, args...)
	case repeatGap:
		ibkrLogger.Infof(format+" (known entitlement gap; repeat probe)", args...)
	case classifiedMiss, notEntitledVerdict:
		ibkrLogger.Infof(format+" (the requester records this verdict)", args...)
	case symbolLookupMiss:
		ibkrLogger.Infof(format+" (symbol-only lookup; the requester classifies the miss)", args...)
	case noDataVerdict:
		ibkrLogger.Infof(format, args...)
	case shouldWarn:
		ibkrLogger.Warnf(format, args...)
	default:
		ibkrLogger.Infof(format, args...)
	}
	return c.dispatchSystemNotice(note, aliasEntry, epoch)
}

func (c *Connection) setClientIDInUseErrorAtEpoch(epoch uint64, message string) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != epoch {
		return
	}
	c.statusMu.Lock()
	c.lastError = clientIDInUseError(c.config.ClientID, message)
	c.statusMu.Unlock()
}

// Message encoding/decoding methods

// sendMessage sends a length-prefixed message with rate limiting
func (c *Connection) sendMessage(msg []byte) error {
	if len(msg) == 0 {
		return definitelyUnsent(fmt.Errorf("cannot send an empty broker message"))
	}
	// Check connection status before queueing - reject if disconnecting
	c.statusMu.RLock()
	status := c.status
	c.statusMu.RUnlock()
	if status != StatusConnected {
		return fmt.Errorf("cannot send message: connection status is %v", status)
	}

	// Use rate limiter for all messages
	admitted := c.outboundSessionState.Load()
	return c.rateLimiter.Submit(RequestTypeGeneral, func() error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()

		if c.writeInProgress.Load() {
			wireLogger.Errorf("CONCURRENT WRITE DETECTED: previous send still in progress")
		}
		c.writeInProgress.Store(true)
		defer c.writeInProgress.Store(false)

		lengthBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(lengthBytes, uint32(len(msg)))

		if err := c.waitForHandshakeReady(); err != nil {
			return err
		}
		var dead *writeFailure
		defer func() { c.endSessionAfterFailedWrite(admitted, dead) }()
		return c.withSessionTransport(admitted, func() error {
			if c.writer == nil {
				return fmt.Errorf("ibkr: send before writer initialised (connection state inconsistent)")
			}
			fields := c.decodeOutboundMessage(msg)
			msgID := determineMessageID(c.serverVersion, msg)

			c.logSuspiciousOutbound(msgID, fields)
			if c.wireTap != nil {
				c.wireTap.RecordOutbound(msgID, msg, fields)
			}

			// Debug: hex dump outgoing message
			c.logOutgoingMessageHex(msg)

			c.setSocketWriteDeadline(time.Now().Add(socketWriteTimeout))
			defer c.setSocketWriteDeadline(time.Time{})

			if _, err := c.writer.Write(lengthBytes); err != nil {
				dead = c.failedWrite(err)
				return err
			}

			if _, err := c.writer.Write(msg); err != nil {
				dead = c.failedWrite(err)
				return err
			}

			c.logPacketOutbound(msg)

			if err := c.writer.Flush(); err != nil {
				dead = c.failedWrite(err)
				return err
			}
			if c.writer.Buffered() > 0 {
				wireLogger.Errorf("flush incomplete: %d bytes still buffered after Flush()", c.writer.Buffered())
			}

			return nil
		})
	})
}

// sendMessageWithType sends a message with specific request type for rate limiting
func (c *Connection) sendMessageWithType(msg []byte, reqType RequestType) error {
	return c.sendMessageWithTypeContext(context.Background(), msg, reqType)
}

func brokerSendError(err error, disposition SendDisposition, typed bool) error {
	if err == nil || !typed {
		return err
	}
	return WithSendDisposition(err, disposition)
}

func brokerSendMayHaveBeenWritten(err error) bool {
	switch SendDispositionOf(err) {
	case SendDispositionMayHaveWritten, SendDispositionUnknown:
		return true
	default:
		return false
	}
}

// sendMessageWithTypeContext sends a message with caller-owned cancellation
// while waiting in the rate limiter. Historical requests use this so an
// interactive caller can leave the paced HMDS queue when its RPC deadline
// expires instead of lingering behind background fan-out.
func (c *Connection) sendMessageWithTypeContext(ctx context.Context, msg []byte, reqType RequestType) error {
	return c.sendMessageWithTypeContextForEpoch(ctx, msg, reqType, 0, false)
}

func (c *Connection) sendMessageWithTypeContextForEpoch(ctx context.Context, msg []byte, reqType RequestType, epoch uint64, requireEpoch bool) error {
	return c.sendMessageWithTypeContextForEpochGuarded(ctx, msg, reqType, epoch, requireEpoch, nil)
}

// sendMessageWithTypeContextForEpochGuarded is the exact broker-instruction
// transport boundary. guard runs once under transportMu after pacing,
// handshake, cancellation, and socket-epoch checks, immediately before any
// frame byte can be written. A guard failure is a definite pre-wire refusal
// and is never retried.
func (c *Connection) sendMessageWithTypeContextForEpochGuarded(ctx context.Context, msg []byte, reqType RequestType, epoch uint64, requireEpoch bool, guard func() error) error {
	return c.sendMessageWithMarketDataMode(ctx, msg, reqType, epoch, requireEpoch, guard, 0)
}

func (c *Connection) sendMessageWithMarketDataMode(ctx context.Context, msg []byte, reqType RequestType, epoch uint64, requireEpoch bool, guard func() error, dataType int) error {
	return c.sendBoundFrames(ctx, msg, reqType, epoch, requireEpoch, guard, dataType, nil)
}

// sendBoundFrames holds one session, evidence and transport admission for a bounded frame group.
func (c *Connection) sendBoundFrames(ctx context.Context, msg []byte, reqType RequestType, epoch uint64, requireEpoch bool, guard func() error, dataType int, additional [][]byte) error {
	// Broker instructions and epoch-bound authority reads must be exactly-once
	// at this transport boundary. In particular, a partial place/cancel/
	// exercise write is not safe to replay, and reqAllOpenOrders has no request
	// ID with which to distinguish a late terminator from a later flight.
	protectedSend := requireEpoch || reqType == RequestTypeOrder
	if len(msg) == 0 {
		return brokerSendError(fmt.Errorf("cannot send an empty broker message"), SendDispositionDefinitelyUnsent, protectedSend)
	}
	for _, frame := range additional {
		if len(frame) == 0 {
			return brokerSendError(fmt.Errorf("cannot send an empty broker message"), SendDispositionDefinitelyUnsent, protectedSend)
		}
	}
	outboundState := c.outboundSessionState.Load()
	// Check connection status before queueing - reject if disconnecting
	c.statusMu.RLock()
	status := c.status
	c.statusMu.RUnlock()
	if status != StatusConnected {
		return brokerSendError(fmt.Errorf("cannot send message: connection status is %v", status), SendDispositionDefinitelyUnsent, protectedSend)
	}

	sendCtx := ctx
	cancel := func() {}
	if protectedSend {
		sendCtx, cancel = context.WithCancel(ctx)
	}
	var dispatchEntered atomic.Bool
	maxRetries := 3
	if protectedSend {
		maxRetries = 0
	}
	err := c.rateLimiter.SubmitWithRetriesContextFunc(sendCtx, reqType, func(dispatchCtx context.Context) error {
		dispatchEntered.Store(true)
		if err := dispatchCtx.Err(); err != nil {
			return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
		}
		if err := c.waitForHandshakeReadyContext(dispatchCtx); err != nil {
			return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
		}
		if err := dispatchCtx.Err(); err != nil {
			return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
		}
		var dead *writeFailure
		defer func() { c.endSessionAfterFailedWrite(outboundState, dead) }()
		err := c.withSessionTransport(outboundState, func() error {
			if protectedSend && c.publicationBarrier != nil {
				// Daemon connector publication takes the exclusive side before it
				// changes the published Connector identity. Acquire this lease only
				// after pacing and transport admission: a queued sender must never
				// keep unpublication waiting while reconnect has the transport
				// paused. Publication and evidence always use this lock order.
				c.publicationBarrier.RLock()
				defer c.publicationBarrier.RUnlock()
			}
			if protectedSend && c.evidenceBarrier != nil {
				// Structural portfolio/session writers take the read side. Holding
				// the exclusive side through the final guard and flush makes the
				// validated projection generation the first-byte authority.
				c.evidenceBarrier.Lock()
				defer c.evidenceBarrier.Unlock()
			}
			// Recheck cancellation while holding transportMu. If the limiter or
			// caller returned while this dispatch was queued, no later socket
			// write can escape after cancel closes sendCtx.
			if err := dispatchCtx.Err(); err != nil {
				return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
			}
			if requireEpoch {
				// Epoch and namespace readiness are one allocator state. Reading
				// them under the same lock closes the reconnect window where an
				// old epoch check could be followed by new-epoch readiness.
				c.reqIDMu.Lock()
				currentEpoch := c.brokerSessionEpoch.Load()
				ready := c.haveNextValidID
				c.reqIDMu.Unlock()
				if currentEpoch != epoch {
					return brokerSendError(fmt.Errorf("broker socket generation changed before request send"), SendDispositionDefinitelyUnsent, true)
				}
				if !ready {
					return brokerSendError(fmt.Errorf("broker id namespace not ready for request send"), SendDispositionDefinitelyUnsent, true)
				}
			}
			if c.writer == nil {
				return brokerSendError(fmt.Errorf("ibkr: send before writer initialised (connection state inconsistent)"), SendDispositionDefinitelyUnsent, protectedSend)
			}
			if protectedSend && (outboundState&1 != 0 || c.outboundSessionState.Load() != outboundState) {
				return brokerSendError(fmt.Errorf("broker outbound session changed before request send"), SendDispositionDefinitelyUnsent, true)
			}
			frames := append([][]byte{msg}, additional...)
			defaultMode := c.marketDataDefaultMode
			currentEpoch := c.BrokerSessionEpoch()
			if defaultMode == 0 || c.marketDataModeEpoch != currentEpoch {
				defaultMode = 1
			}
			repairMode := c.marketDataModeDirty && c.marketDataModeEpoch == currentEpoch && determineMessageID(c.serverVersion, msg) == reqMktData
			if dataType != 0 || repairMode {
				requestedMode := dataType
				if requestedMode == 0 {
					requestedMode = defaultMode
				}
				frames = [][]byte{c.encodeMsg(reqMarketDataType, 1, requestedMode), msg, c.encodeMsg(reqMarketDataType, 1, defaultMode)}
			}

			if guard != nil {
				if err := guard(); err != nil {
					return brokerSendError(fmt.Errorf("broker wire guard: %w", err), SendDispositionDefinitelyUnsent, protectedSend)
				}
			}
			// The outbound generation and invalidation flag are protected by
			// transportMu, which is still held here. This is the last lifecycle
			// read before the first byte and therefore the write linearization
			// point relative to Disconnect/connection loss.
			if err := dispatchCtx.Err(); err != nil {
				return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
			}
			if protectedSend && (outboundState&1 != 0 || c.outboundSessionState.Load() != outboundState) {
				return brokerSendError(fmt.Errorf("broker outbound session changed before request send"), SendDispositionDefinitelyUnsent, true)
			}
			bufferedBefore := c.writer.Buffered()
			accepted := 0
			if dataType != 0 || repairMode {
				c.marketDataDefaultMode, c.marketDataModeEpoch, c.marketDataModeDirty = defaultMode, currentEpoch, true
			}
			c.setSocketWriteDeadline(time.Now().Add(socketWriteTimeout))
			defer c.setSocketWriteDeadline(time.Time{})
			for _, frame := range frames {
				fields := c.decodeOutboundMessage(frame)
				msgID := determineMessageID(c.serverVersion, frame)
				c.logSuspiciousOutbound(msgID, fields)
				c.logOutgoingMessageHex(frame)
				lengthBytes := make([]byte, 4)
				binary.BigEndian.PutUint32(lengthBytes, uint32(len(frame)))
				n, err := c.writer.Write(lengthBytes)
				accepted += n
				if err != nil {
					dead = c.failedWrite(err)
					return brokerSendError(err, bufferedWriteDisposition(c.writer, bufferedBefore, accepted), protectedSend)
				}
				n, err = c.writer.Write(frame)
				accepted += n
				if err != nil {
					dead = c.failedWrite(err)
					return brokerSendError(err, bufferedWriteDisposition(c.writer, bufferedBefore, accepted), protectedSend)
				}
				if c.wireTap != nil {
					c.wireTap.RecordOutbound(msgID, frame, fields)
				}
				c.logPacketOutbound(frame)
			}
			if err := c.writer.Flush(); err != nil {
				dead = c.failedWrite(err)
				return brokerSendError(err, bufferedWriteDisposition(c.writer, bufferedBefore, accepted), protectedSend)
			}
			if dataType != 0 || repairMode {
				c.marketDataModeDirty = false
			}
			// Only explicit mode setters change the default, and only after a
			// successful send. Temporary request overrides leave it untouched.
			if dataType == 0 && determineMessageID(c.serverVersion, msg) == reqMarketDataType {
				fields := c.decodeOutboundMessage(msg)
				if len(fields) >= 3 {
					if mode, err := strconv.Atoi(fields[2]); err == nil && mode >= 1 && mode <= 4 {
						c.marketDataDefaultMode, c.marketDataModeEpoch, c.marketDataModeDirty = mode, c.BrokerSessionEpoch(), false
					}
				}
			}

			return nil
		})
		if errors.Is(err, errOutboundSessionEnded) {
			return brokerSendError(err, SendDispositionDefinitelyUnsent, protectedSend)
		}
		return err
	}, maxRetries)
	// SubmitWithRetriesContext has its own completion deadline. Cancel its
	// child before returning so a queued dispatch cannot later reach the wire.
	cancel()
	if !protectedSend || err == nil {
		return err
	}
	if _, ok := errors.AsType[*SendDispositionError](err); ok {
		return err
	}
	// A limiter-level return after dispatch began is conservatively uncertain:
	// the transport callback may still be finishing. The caller must poison or
	// reconcile. A request that never entered is proven pre-wire because the
	// canceled child is rechecked under transportMu.
	if !dispatchEntered.Load() {
		return brokerSendError(err, SendDispositionDefinitelyUnsent, true)
	}
	return brokerSendError(err, SendDispositionUnknown, true)
}

// bufferedWriteDisposition distinguishes a writer refusal that accepted no
// frame byte from a partial or direct write. bufio retains unwritten bytes
// after a failed flush; newly accepted bytes still buffered prove zero wire
// exposure. A nil writer or bytes already buffered before the write make the
// answer conservative (may have written).
func bufferedWriteDisposition(writer *bufio.Writer, bufferedBefore, accepted int) SendDisposition {
	if writer == nil || bufferedBefore != 0 {
		return SendDispositionMayHaveWritten
	}
	if accepted >= 0 && writer.Buffered() >= accepted {
		return SendDispositionDefinitelyUnsent
	}
	return SendDispositionMayHaveWritten
}

func (c *Connection) logOutgoingMessageHex(msg []byte) {
	if !c.logWireHex || len(msg) < 4 {
		return
	}

	var msgType int32
	var hasNullAfterType bool

	if c.serverVersion >= 100 && len(msg) >= 4 {
		msgType = int32(binary.BigEndian.Uint32(msg[:4]))
		if len(msg) > 4 && msg[4] == 0x00 {
			hasNullAfterType = true
		}
	}

	// Show first 80 bytes or entire message if shorter
	dumpLen := min(len(msg), 80)

	var hexStr strings.Builder
	for i := range dumpLen {
		hexStr.WriteString(fmt.Sprintf("%02x ", msg[i]))
		if (i+1)%16 == 0 {
			hexStr.WriteString("\n                ")
		}
	}
	if dumpLen < len(msg) {
		hexStr.WriteString(fmt.Sprintf("... (%d more bytes)", len(msg)-dumpLen))
	}

	log.Printf("[WIRE OUT] msgType=%d len=%d nullAfterType=%v\n                %s",
		msgType, len(msg), hasNullAfterType, hexStr.String())
}

// logSuspiciousOutbound inspects encoded payloads to highlight frames that
// frequently trigger IBKR MART/320 parser faults (e.g., reqID/conID set to 0).
// It intentionally works on already-encoded messages to avoid allocating in the
// request builders and focuses on reqMktData, reqHistoricalData, and
// reqContractData frames where misaligned fields are most disruptive.
type protocolWarning struct {
	Summary string
	Key     string
	Symbol  string
	// Expected marks a frame the broker resolves itself: a market-data
	// request naming symbol, security type, exchange and currency needs no
	// conID. It is kept as parser context but is not a misalignment.
	Expected bool
}

func (c *Connection) logSuspiciousOutbound(msgID int, fields []string) {
	if len(fields) == 0 {
		return
	}
	var warning protocolWarning
	var ok bool
	var category string

	switch msgID {
	case reqMktData:
		warning, ok = summarizeReqMktDataFields(fields)
		category = "reqMktData"
	case reqContractData:
		warning, ok = summarizeReqContractFields(fields)
		category = "reqContractData"
	case reqHistoricalData:
		warning, ok = summarizeReqHistoricalFields(fields)
		category = "reqHistoricalData"
	default:
		return
	}

	if !ok {
		return
	}

	if warning.Symbol != "" {
		c.recordSuspiciousSummary(warning.Symbol, warning.Summary)
	}

	if !c.shouldLogSuspicious(warning.Key) {
		return
	}
	switch {
	case warning.Expected:
		ibkrLogger.Debugf("%s for %s sent by contract description: %s", category, warning.Symbol, warning.Summary)
	case warning.Symbol != "":
		ibkrLogger.Warnf("[WARNING] Protocol misalignment for %s via %s: %s", warning.Symbol, category, warning.Summary)
	default:
		ibkrLogger.Warnf("[WARNING] Protocol misalignment (%s): %s", category, warning.Summary)
	}
}

func (c *Connection) recordSuspiciousSummary(symbol, summary string) {
	if symbol == "" || summary == "" {
		return
	}
	c.suspectMu.Lock()
	c.suspectSummaries[symbol] = summary
	c.suspectMu.Unlock()
}

func (c *Connection) latestSuspiciousSummary(symbol string) string {
	if symbol == "" {
		return ""
	}
	c.suspectMu.Lock()
	summary := c.suspectSummaries[symbol]
	c.suspectMu.Unlock()
	return summary
}

func (c *Connection) allSuspiciousSummaries() []string {
	c.suspectMu.Lock()
	defer c.suspectMu.Unlock()
	if len(c.suspectSummaries) == 0 {
		return nil
	}
	keys := make([]string, 0, len(c.suspectSummaries))
	for sym := range c.suspectSummaries {
		keys = append(keys, sym)
	}
	slices.Sort(keys)
	result := make([]string, 0, len(keys))
	for _, sym := range keys {
		result = append(result, fmt.Sprintf("%s: %s", sym, c.suspectSummaries[sym]))
	}
	return result
}

func (c *Connection) parserContext(symbol string) string {
	if symbol != "" {
		if summary := c.latestSuspiciousSummary(symbol); summary != "" {
			return summary
		}
	}
	if summaries := c.allSuspiciousSummaries(); len(summaries) > 0 {
		return strings.Join(summaries, "; ")
	}
	return ""
}

func (c *Connection) observeContractTiming(symbol string, elapsed time.Duration, resolved bool) {
	if symbol == "" || elapsed <= 0 {
		return
	}

	c.contractTimingMu.Lock()
	if prev, ok := c.contractTimings[symbol]; !ok || elapsed > prev {
		c.contractTimings[symbol] = elapsed
	}
	c.contractTimingMu.Unlock()

	if elapsed >= 500*time.Millisecond || !resolved {
		status := "resolved"
		if !resolved {
			status = "pending"
		}
		ibkrLogger.Infof("Contract detail latency %s: %s (%s)", symbol, elapsed, status)
	}
}

func (c *Connection) shouldLogSuspicious(key string) bool {
	if key == "" {
		return false
	}
	c.suspectMu.Lock()
	defer c.suspectMu.Unlock()
	if _, exists := c.suspectFlags[key]; exists {
		return false
	}
	c.suspectFlags[key] = struct{}{}
	return true
}

func summarizeReqMktDataFields(fields []string) (protocolWarning, bool) {
	if len(fields) < 8 {
		return protocolWarning{}, false
	}
	reqID := fieldValue(fields, 2)
	conID := fieldValue(fields, 3)
	symbol := fieldValue(fields, 4)
	secType := fieldValue(fields, 5)
	exchange := fieldValue(fields, 10)
	primary := fieldValue(fields, 11)
	currency := fieldValue(fields, 12)
	// buildReqMktDataFields: deltaNeutral at 15, then ticks, snapshot and
	// regulatory snapshot; a combo carries its leg count before them.
	tail := 16
	if secType == "BAG" {
		tail++
	}
	generic := fieldValue(fields, tail)
	snapshot := fieldValue(fields, tail+1)
	regSnap := fieldValue(fields, tail+2)
	if reqID != "0" && reqID != "" && conID != "0" {
		return protocolWarning{}, false
	}
	summary := fmt.Sprintf("reqID=%s conID=%s symbol=%s exch=%s primary=%s ticks=%s snap=%s regSnap=%s",
		reqID, conID, symbol, exchange, primary, generic, snapshot, regSnap)
	if conID == "0" {
		summary += " (contract details pending)"
	}
	key := fmt.Sprintf("mkt:%s:%s", symbol, conID)
	expected := reqID != "0" && reqID != "" && conID == "0" && symbol != "" && secType != "" && exchange != "" && currency != ""
	return protocolWarning{Summary: summary, Key: key, Symbol: symbol, Expected: expected}, true
}

func summarizeReqContractFields(fields []string) (protocolWarning, bool) {
	// Contract detail REQUESTS are supposed to have conID=0 - that's how you ASK for the conID!
	// Only market data and historical requests with conID=0 are problematic.
	// Suppress all warnings for reqContractData to avoid false positives during pre-warming.
	return protocolWarning{}, false
}

func summarizeReqHistoricalFields(fields []string) (protocolWarning, bool) {
	if len(fields) < 6 {
		return protocolWarning{}, false
	}
	reqID := fieldValue(fields, 1)
	if fieldValue(fields, 2) == "" {
		return protocolWarning{}, false
	}
	conID := fieldValue(fields, 2)
	symbol := fieldValue(fields, 3)
	whatToShow := fieldValue(fields, 19)
	if reqID != "0" && conID != "0" {
		return protocolWarning{}, false
	}
	summary := fmt.Sprintf("reqID=%s conID=%s symbol=%s what=%s", reqID, conID, symbol, whatToShow)
	if conID == "0" {
		summary += " (contract details pending)"
	}
	key := fmt.Sprintf("hist:%s:%s", symbol, reqID)
	return protocolWarning{Summary: summary, Key: key, Symbol: symbol}, true
}

func fieldValue(fields []string, idx int) string {
	if idx < 0 || idx >= len(fields) {
		return ""
	}
	return fields[idx]
}

func (c *Connection) logPacketOutbound(payload []byte) {
	c.packetLoggerMu.RLock()
	logger := c.packetLogger
	c.packetLoggerMu.RUnlock()
	if logger == nil || len(payload) == 0 {
		return
	}
	msgID := determineMessageID(c.serverVersion, payload)
	label := fmt.Sprintf("out msgID=%d", msgID)
	clone := make([]byte, len(payload))
	copy(clone, payload)
	logger.Outbound(label, clone)
}

func determineMessageID(serverVersion int, payload []byte) int {
	if len(payload) == 0 {
		return 0
	}
	if serverVersion >= 100 && len(payload) >= 4 {
		return int(binary.BigEndian.Uint32(payload[:4]))
	}
	idx := bytes.IndexByte(payload, '\x00')
	if idx == -1 {
		idx = len(payload)
	}
	id, err := strconv.Atoi(string(payload[:idx]))
	if err != nil {
		return -1
	}
	return id
}

func managedAccountsField(fields []string) string {
	if len(fields) <= 1 {
		return ""
	}
	if len(fields) > 2 {
		if _, err := strconv.Atoi(strings.TrimSpace(fields[1])); err == nil {
			return strings.TrimSpace(fields[2])
		}
	}
	return strings.TrimSpace(fields[1])
}

// accountCodeConcrete reports whether account names one concrete account
// code usable in account-scoped requests (reqAcctData, reqPnL). The
// aggregate "All" and comma-separated managedAccounts lists are session
// aggregates, not account codes — TWS rejects them with error 321.
func accountCodeConcrete(account string) bool {
	account = strings.TrimSpace(account)
	if account == "" || strings.EqualFold(account, "All") {
		return false
	}
	return !strings.ContainsAny(account, ", \t")
}

// parseManagedAccounts splits a raw msgManagedAccts value into its concrete
// account codes. Aggregates and empty entries are dropped.
func parseManagedAccounts(managed string) []string {
	var out []string
	for entry := range strings.SplitSeq(managed, ",") {
		entry = strings.TrimSpace(entry)
		if accountCodeConcrete(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// firstConcreteAccountCode extracts a usable account code from a
// managedAccounts-style value: a concrete code passes through, a
// comma-separated list yields its first entry, and aggregates ("All",
// empty) yield "" — TWS resolves an empty acctCode to the session's
// account for single-account logins.
func firstConcreteAccountCode(account string) string {
	account = strings.TrimSpace(account)
	if strings.EqualFold(account, "All") {
		return ""
	}
	first, _, _ := strings.Cut(account, ",")
	first = strings.TrimSpace(first)
	if accountCodeConcrete(first) {
		return first
	}
	return ""
}

// readMessage reads a length-prefixed message
func (c *Connection) readMessage() ([]byte, error) {
	// Read message length (4 bytes)
	lengthBytes := make([]byte, 4)
	// Debug: Reading message length
	if _, err := io.ReadFull(c.reader, lengthBytes); err != nil {
		// Only log non-timeout errors (timeouts are expected when no messages)
		// and not a socket this side closed on purpose.
		if netErr, ok := err.(net.Error); (!ok || !netErr.Timeout()) && !errors.Is(err, net.ErrClosed) {
			c.logReadFailure(connectLogger, false, err, "Client %d: Failed to read length: %v", c.config.ClientID, err)
		}
		return nil, err
	}

	msgLength := binary.BigEndian.Uint32(lengthBytes)
	// Debug: Message length = %d bytes

	if msgLength == 0 {
		return []byte{}, nil
	}

	// Sanity cap: 16 MB. Some IBKR responses can exceed the old 1 MB cap;
	// 16 MB is well above any realistic frame while still rejecting a
	// gateway that's gone rogue (or a wire that's been hijacked).
	if msgLength > 16*1024*1024 {
		return nil, fmt.Errorf("message too large: %d bytes", msgLength)
	}

	// Read message body
	msgBytes := make([]byte, msgLength)
	// Debug: Reading message body
	if _, err := io.ReadFull(c.reader, msgBytes); err != nil {
		c.logReadFailure(connectLogger, false, err, "Client %d: Failed to read body: %v", c.config.ClientID, err)
		return nil, err
	}

	// Debug: Successfully read message
	return msgBytes, nil
}

func (c *Connection) resetHandshakeReady() {
	c.handshakeMu.Lock()
	c.handshakeReady = make(chan struct{})
	c.handshakeMu.Unlock()
}

func (c *Connection) signalHandshakeReady() {
	c.handshakeMu.RLock()
	ch := c.handshakeReady
	c.handshakeMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (c *Connection) waitForHandshakeReady() error {
	return c.waitForHandshakeReadyContext(context.Background())
}

func (c *Connection) waitForHandshakeReadyContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.handshakeMu.RLock()
	ch := c.handshakeReady
	c.handshakeMu.RUnlock()
	if ch == nil {
		return fmt.Errorf("handshake readiness channel not initialized")
	}

	select {
	case <-ch:
		return nil
	default:
	}

	timeout := c.config.ConnectTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return fmt.Errorf("connection context closed before handshake ready: %w", c.ctx.Err())
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for handshake readiness")
	}
}

// encodeMsg encodes fields into IBKR message format.
//
// The IBKR protocol uses null-terminated fields within a length-prefixed frame.
// We strictly maintain field order per the TWS API reference (e.g., reqMktData v11)
// and avoid introducing extra placeholders that would shift subsequent fields.
func (c *Connection) encodeMsg(fields ...any) []byte {
	var buf bytes.Buffer

	for i, field := range fields {
		if i == 0 && c.serverVersion >= 100 {
			// For v100+: encode msgID as 4-byte binary, NO null terminator
			// (adding null causes field shift per cffaed9 analysis)
			switch v := field.(type) {
			case int:
				if v < math.MinInt32 || v > math.MaxInt32 {
					return nil
				}
				binary.Write(&buf, binary.BigEndian, int32(v))
			case int32:
				binary.Write(&buf, binary.BigEndian, v)
			case int64:
				if v < math.MinInt32 || v > math.MaxInt32 {
					return nil
				}
				binary.Write(&buf, binary.BigEndian, int32(v))
			default:
				return nil
			}
			continue
		}

		switch v := field.(type) {
		case int:
			buf.WriteString(strconv.Itoa(v))
		case int64:
			buf.WriteString(strconv.FormatInt(v, 10))
		case float64:
			buf.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
		case string:
			buf.WriteString(v)
		case bool:
			if v {
				buf.WriteString("1")
			} else {
				buf.WriteString("0")
			}
		default:
			buf.WriteString(fmt.Sprintf("%v", v))
		}
		buf.WriteByte('\x00')
	}

	return append([]byte(nil), buf.Bytes()...)
}

func ensureASCII(label, value string) error {
	if value == "" {
		return nil
	}
	if !isASCIIPrintable(value) {
		return fmt.Errorf("%s contains non-ASCII characters", label)
	}
	return nil
}

func isASCIIPrintable(s string) bool {
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

// decodeMessage decodes an IBKR message payload into trimmed string fields.
// Empty fields are dropped; exact-position tests should call decodeFields.
func (c *Connection) decodeMessage(msgBytes []byte) []string {
	if len(msgBytes) == 0 {
		return []string{}
	}

	if c.serverVersion >= 100 && len(msgBytes) >= 4 {
		msgType := binary.BigEndian.Uint32(msgBytes[:4])

		result := []string{strconv.Itoa(int(msgType))}
		remaining := msgBytes[4:]
		if msgType == uint32(msgSystemNotification) {
			result = append(result, string(remaining))
			return result
		}
		if c.serverVersion >= minServerVerProtoBufPlaceOrder {
			if fields, ok := summarizeInboundOrderProtoCallback(int(msgType), remaining); ok {
				return fields
			}
		}
		raw := bytes.SplitSeq(remaining, []byte{'\x00'})
		for field := range raw {
			result = append(result, string(field))
		}
		return result
	}

	var result []string
	raw := bytes.SplitSeq(msgBytes, []byte{'\x00'})
	for field := range raw {
		result = append(result, string(field))
	}
	return result
}

type systemNotification struct {
	tickerID                int64
	timestamp               time.Time
	code                    int
	message                 string
	advancedOrderRejectJSON string
}

func parseSystemNotificationPayload(payload []byte) (*systemNotification, error) {
	var note systemNotification
	buf := payload

	for len(buf) > 0 {
		tag, n := binary.Uvarint(buf)
		if n <= 0 {
			return nil, fmt.Errorf("invalid protobuf tag for system notification")
		}
		buf = buf[n:]
		fieldNum := int(tag >> 3)
		wireType := int(tag & 0x7)

		switch wireType {
		case 0: // varint
			val, m := binary.Uvarint(buf)
			if m <= 0 {
				return nil, fmt.Errorf("invalid varint for system notification field %d", fieldNum)
			}
			buf = buf[m:]
			switch fieldNum {
			case 1:
				if val == math.MaxUint64 {
					note.tickerID = -1
				} else {
					note.tickerID = int64(val)
				}
			case 2:
				note.timestamp = time.Unix(0, int64(val)*int64(time.Millisecond))
			case 3:
				note.code = int(val)
			}
		case 2: // length-delimited (message string)
			length, m := binary.Uvarint(buf)
			if m <= 0 {
				return nil, fmt.Errorf("invalid length for system notification field %d", fieldNum)
			}
			buf = buf[m:]
			if length > uint64(len(buf)) {
				return nil, fmt.Errorf("system notification field %d length overflow", fieldNum)
			}
			val := buf[:length]
			buf = buf[length:]
			switch fieldNum {
			case 4:
				note.message = string(val)
			case 5:
				note.advancedOrderRejectJSON = string(val)
			}
		default:
			return nil, fmt.Errorf("unsupported wire type %d in system notification", wireType)
		}
	}

	if note.message == "" {
		return nil, fmt.Errorf("system notification missing message text")
	}

	return &note, nil
}

// snapshotHandlers returns a copy of the legacy (non-epoch) handlers for a
// message ID. The copy is built under the read lock so callers can run it
// without racing handler removal from callbacks running under other locks.
func (c *Connection) snapshotHandlers(msgID int) []func([]string) {
	c.handlersMu.RLock()
	defer c.handlersMu.RUnlock()
	entries := c.msgHandlers[msgID]
	if len(entries) == 0 {
		return nil
	}
	fns := make([]func([]string), 0, len(entries))
	for _, entry := range entries {
		if entry.fn != nil {
			fns = append(fns, entry.fn)
		}
	}
	return fns
}

// dispatchHandlers invokes a stable copy of both legacy and epoch-aware
// handlers. Epoch-aware handlers receive the socket generation that read the
// frame, including when an early message is buffered and replayed later.
func (c *Connection) dispatchHandlers(msgID int, fields []string, epoch uint64) bool {
	c.handlersMu.RLock()
	entries := append([]handlerEntry(nil), c.msgHandlers[msgID]...)
	c.handlersMu.RUnlock()
	for _, entry := range entries {
		if entry.fnAtEpoch != nil {
			entry.fnAtEpoch(fields, epoch)
		} else if entry.fn != nil {
			entry.fn(fields)
		}
	}
	return len(entries) > 0
}

func (c *Connection) dispatchEpochHandlers(msgID int, fields []string, epoch uint64) bool {
	c.handlersMu.RLock()
	entries := append([]handlerEntry(nil), c.msgHandlers[msgID]...)
	c.handlersMu.RUnlock()
	called := false
	for _, entry := range entries {
		if entry.fnAtEpoch != nil {
			entry.fnAtEpoch(fields, epoch)
			called = true
		}
	}
	return called
}

// UnregisterHandler removes a previously registered handler for a message type.
func (c *Connection) UnregisterHandler(msgID int, handlerID uint64) {
	c.handlersMu.Lock()
	defer c.handlersMu.Unlock()
	entries := c.msgHandlers[msgID]
	if len(entries) == 0 {
		return
	}
	for i, entry := range entries {
		if entry.id == handlerID {
			entries = append(entries[:i], entries[i+1:]...)
			break
		}
	}
	if len(entries) == 0 {
		delete(c.msgHandlers, msgID)
	} else {
		c.msgHandlers[msgID] = entries
	}
}

// RequestContractDetails sends a request to retrieve contract details for a contract.
// Returns the reqID used for the request.
func (c *Connection) RequestContractDetails(contract Contract) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}
	if err := c.sendContractDetailsRequest(contract, reqID); err != nil {
		return 0, err
	}
	return reqID, nil
}

func (c *Connection) sendContractDetailsRequest(contract Contract, reqID int) error {
	return c.sendMessage(c.contractDetailsRequestMessage(context.Background(), contract, reqID))
}

// sendContractDetailsRequestContext is sendContractDetailsRequest with
// caller-owned cancellation and pacing priority while queued in the rate
// limiter. The chain prewarm and per-leg option resolution use it so a
// background-tagged fan-out rides the limiter's background lane instead of
// pre-booking the message bucket ahead of interactive reads.
func (c *Connection) sendContractDetailsRequestContext(ctx context.Context, contract Contract, reqID int) error {
	return c.sendMessageWithTypeContext(ctx, c.contractDetailsRequestMessage(ctx, contract, reqID), RequestTypeGeneral)
}

func (c *Connection) sendContractDetailsRequestForEpoch(ctx context.Context, contract Contract, reqID int, epoch uint64) error {
	return c.sendMessageWithTypeContextForEpoch(ctx, c.contractDetailsRequestMessage(ctx, contract, reqID), RequestTypeGeneral, epoch, true)
}

func (c *Connection) contractDetailsRequestMessage(ctx context.Context, contract Contract, reqID int) []byte {
	c.registerReqAlias(ctx, reqID, contract)

	// Handle strike field: IB API expects empty string (not "0") for non-option contracts
	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}
	multiplierField := ""
	if strings.EqualFold(contract.SecType, "OPT") && contract.Multiplier != 0 {
		multiplierField = strconv.Itoa(contract.Multiplier)
	}

	// Equity primary exchange must be empty during stock discovery (conID=0).
	// For OPT discovery, the underlying primary hint is source selection:
	// SPY/ETF options need SMART+ARCA to match TWS' SPY ARCA chain source.
	primaryField := ""
	if contract.PrimaryExch != "" && (contract.ConID != 0 || strings.EqualFold(contract.SecType, "OPT")) {
		primaryField = contract.PrimaryExch
	}

	// LocalSymbol and TradingClass can be empty during discovery.
	// The official IB API sends these fields but leaves them blank for initial requests.
	localSymbol := contract.LocalSymbol
	tradingClass := contract.TradingClass

	// Discovery requests need SMART defaults. An exact positive-ConID lookup
	// deliberately does not: an empty executable route is the fact being
	// resolved, and fabricating SMART would turn route acquisition into an
	// alternate-routing request.
	exchangeField := contract.Exchange
	currencyField := contract.Currency
	if contract.ConID == 0 {
		exchangeField = ifEmpty(exchangeField, "SMART")
		currencyField = ifEmpty(currencyField, "USD")
	}

	fields := []any{
		reqContractData,
		8,     // version
		reqID, // request id
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField, // use empty string for stocks, actual value for options
		contract.Right,
		multiplierField,
		exchangeField,
		primaryField,
		currencyField,
		localSymbol,
		tradingClass,
		0, // includeExpired = false
		contract.SecIDType,
		contract.SecID,
		"", // issuerId (required for server >= 147, added for server 203)
	}

	msg := c.encodeMsg(fields...)

	// By-fields STK discovery legitimately sends primary='' with conID=0
	// (see primaryField above); trace the wire shape only under debug.
	if contract.SecType == "STK" && contract.PrimaryExch == "" && logging.LevelEnabled(logging.LevelDebug) {
		wireLogger.Debugf("[cid=%d] reqContractData by-fields STK discovery symbol=%s reqID=%d local=%q class=%q fields=%v",
			c.config.ClientID, contract.Symbol, reqID, localSymbol, tradingClass, c.decodeMessage(msg))
	}

	return msg
}

func ifEmpty(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Public API methods

// SetMarketDataType sets the market data type (live, delayed, etc.)
func (c *Connection) SetMarketDataType(dataType int) error {
	if dataType < 1 || dataType > 4 {
		return fmt.Errorf("invalid market data type %d", dataType)
	}
	return c.setMarketDataTypeAtEpoch(dataType, c.BrokerSessionEpoch())
}

// restoreFrozenMarketDataTypeUnlessCompeting restores frozen mode when safe.
func (c *Connection) restoreFrozenMarketDataTypeUnlessCompeting() error {
	c.competingMu.RLock()
	defer c.competingMu.RUnlock()
	if c.competingLiveSession {
		return nil
	}
	return c.SetMarketDataType(2)
}

func (c *Connection) setMarketDataTypeAtEpoch(dataType int, epoch uint64) error {
	msg := c.encodeMsg(reqMarketDataType, 1, dataType)
	return c.sendMessageWithTypeContextForEpochGuarded(context.Background(), msg, RequestTypeGeneral, epoch, true, nil)
}

// MarketDataType returns the current market data type for a reqID.
// 1=RealTime, 2=Frozen, 3=Delayed, 4=DelayedFrozen. 0 if unknown.
func (c *Connection) MarketDataType(reqID int) int {
	c.mktDataTypeMu.RLock()
	defer c.mktDataTypeMu.RUnlock()
	if v, ok := c.mktDataType[reqID]; ok {
		return v
	}
	return 0
}

func (c *Connection) recordHeartbeatAtEpoch(epoch uint64, heartbeatNano int64) bool {
	if c == nil || heartbeatNano <= 0 {
		return false
	}
	c.inboundEpochMu.RLock()
	defer c.inboundEpochMu.RUnlock()
	if epoch != c.BrokerSessionEpoch() {
		return false
	}
	c.lastHeartbeatNano.Store(heartbeatNano)
	return true
}

func (c *Connection) processMarketDataTypeAtEpoch(fields []string, epoch uint64) bool {
	if len(fields) < 4 {
		return false
	}
	rid, err := strconv.Atoi(fields[2])
	if err != nil {
		return false
	}
	dt, err := strconv.Atoi(fields[3])
	if err != nil {
		return false
	}
	c.inboundEpochMu.RLock()
	defer c.inboundEpochMu.RUnlock()
	if epoch != c.BrokerSessionEpoch() {
		return false
	}
	c.mktDataTypeMu.Lock()
	c.mktDataType[rid] = dt
	c.mktDataTypeMu.Unlock()
	ibkrLogger.Debugf("[cid=%d] MarketDataType notice: reqID=%d, type=%d", c.config.ClientID, rid, dt)
	return true
}

// PlaceOrder sends a placeOrder request using the v45+ wire format. The default
// build returns [ErrTradingDisabled]; the "trading" build enables the raw write
// but does not grant application submit authority. A nil error means the frame
// was written, not that IBKR accepted or finalized the order.
func (c *Connection) PlaceOrder(order *IBKROrder) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.placeOrder(context.Background(), order, nil, nil)
}

// PlacePaperOrder validates gate against the connection and sends a paper
// placeOrder request in either build mode. The gate is connection evidence,
// not application submit authority. A nil error means the frame was written,
// not that IBKR accepted or finalized the order.
func (c *Connection) PlacePaperOrder(gate PaperOrderGate, order *IBKROrder) error {
	if err := gate.validateConnection(c); err != nil {
		return definitelyUnsent(err)
	}
	return c.placeOrder(context.Background(), order, nil, nil)
}

func (c *Connection) placePaperOrderForEpochGuarded(ctx context.Context, gate PaperOrderGate, order *IBKROrder, epoch uint64, guard func() error) error {
	if err := gate.validateConnection(c); err != nil {
		return definitelyUnsent(err)
	}
	return c.placeOrder(ctx, order, &epoch, guard)
}

func (c *Connection) placeOrderForEpochGuarded(ctx context.Context, order *IBKROrder, epoch uint64, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.placeOrder(ctx, order, &epoch, guard)
}

func (c *Connection) placeOrder(ctx context.Context, order *IBKROrder, expectedEpoch *uint64, guard func() error) error {
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker order context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if order == nil {
		return definitelyUnsent(fmt.Errorf("order is nil"))
	}
	if !c.IsConnected() {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	if c.serverVersion > 0 && c.serverVersion < minServerVerProtoBufPlaceOrder {
		return definitelyUnsent(fmt.Errorf("server version %d is too old for placeOrder v45+ encoding; upgrade TWS/IB Gateway", c.serverVersion))
	}

	epoch, err := preparePlaceOrder(order, c, expectedEpoch)
	if err != nil {
		return definitelyUnsent(err)
	}
	if !order.Transmit {
		order.Transmit = true
	}
	order.WhatIf = false
	c.clearWhatIfOrderID(order.OrderID)

	if err := c.sendPlaceOrderFrameGuarded(ctx, order, epoch, guard); err != nil {
		return err
	}

	now := time.Now()
	c.ordersMu.Lock()
	order.Status = "Submitted"
	order.SubmittedTime = now
	if order.CreatedTime.IsZero() {
		order.CreatedTime = now
	}
	if order.Remaining == 0 {
		order.Remaining = order.TotalQty
	}
	c.openOrders[order.OrderID] = order
	c.ordersMu.Unlock()

	return nil
}

// CancelOrder sends a cancelOrder request for an existing order ID. The
// default build returns [ErrTradingDisabled]; the "trading" build enables the
// raw write but does not grant application cancel authority. A nil error means
// the frame was written, not that IBKR confirmed cancellation.
func (c *Connection) CancelOrder(orderID int) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	epoch, err := c.captureBrokerInstructionEpoch()
	if err != nil {
		return definitelyUnsent(err)
	}
	return c.cancelOrderForEpoch(orderID, epoch)
}

// CancelPaperOrder validates gate against the connection and sends a paper
// cancelOrder request in either build mode. The gate is connection evidence,
// not application cancel authority. A nil error means the frame was written,
// not that IBKR confirmed cancellation.
func (c *Connection) CancelPaperOrder(gate PaperOrderGate, orderID int) error {
	if err := gate.validateConnection(c); err != nil {
		return definitelyUnsent(err)
	}
	epoch, err := c.captureBrokerInstructionEpoch()
	if err != nil {
		return definitelyUnsent(err)
	}
	return c.cancelOrderForEpoch(orderID, epoch)
}

func (c *Connection) cancelPaperOrderForEpochGuarded(ctx context.Context, gate PaperOrderGate, orderID int, epoch uint64, guard func() error) error {
	if err := gate.validateConnection(c); err != nil {
		return definitelyUnsent(err)
	}
	return c.cancelOrderForEpochGuarded(ctx, orderID, epoch, guard)
}

func (c *Connection) cancelOrderForEpoch(orderID int, epoch uint64) error {
	return c.cancelOrderForEpochGuarded(context.Background(), orderID, epoch, nil)
}

func (c *Connection) cancelOrderForEpochGuarded(ctx context.Context, orderID int, epoch uint64, guard func() error) error {
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.IsConnected() {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}

	msg, err := c.encodeCancelOrderMessage(orderID)
	if err != nil {
		return definitelyUnsent(err)
	}
	if err := c.sendMessageWithTypeContextForEpochGuarded(ctx, msg, RequestTypeOrder, epoch, true, guard); err != nil {
		return err
	}

	return nil
}

func clonePlaceOrderFields() []string {
	fields := make([]string, len(placeOrderBaseFields))
	copy(fields, placeOrderBaseFields)
	return fields
}

func assignPlaceOrderFields(fields []string, order *IBKROrder) {
	setIntField(fields, 1, order.OrderID)
	setIntField(fields, 2, order.ConID)
	setStringField(fields, 3, order.Symbol)
	setStringField(fields, 4, order.SecType)
	setStringField(fields, 5, order.Expiry)
	if order.Strike != 0 {
		setFloatField(fields, 6, order.Strike)
	}
	setStringField(fields, 7, order.Right)
	setStringField(fields, 8, order.Multiplier)
	if order.Exchange != "" {
		setStringField(fields, 9, order.Exchange)
	}
	setStringField(fields, 10, order.PrimaryExch)
	if order.Currency != "" {
		setStringField(fields, 11, order.Currency)
	}
	setStringField(fields, 12, order.LocalSymbol)
	setStringField(fields, 13, order.TradingClass)
	setStringField(fields, 14, order.SecIDType)
	setStringField(fields, 15, order.SecID)
	setStringField(fields, 16, strings.ToUpper(order.Action))
	setIntField(fields, 17, order.TotalQty)
	setStringField(fields, 18, strings.ToUpper(order.OrderType))
	if order.OrderType != "MKT" && order.LmtPrice != 0 {
		setFloatField(fields, 19, order.LmtPrice)
	}
	if order.AuxPrice != 0 {
		setFloatField(fields, 20, order.AuxPrice)
	}
	setStringField(fields, 21, strings.ToUpper(order.TIF))
	setStringField(fields, 22, order.OcaGroup)
	setStringField(fields, 23, order.Account)
	if order.OpenClose != "" {
		setStringField(fields, 24, order.OpenClose)
	}
	setIntFieldWithZero(fields, 25, order.Origin)
	setStringField(fields, 26, order.OrderRef)
	setBoolField(fields, 27, order.Transmit)
	setIntFieldWithZero(fields, 28, order.ParentID)
	setBoolField(fields, 29, order.BlockOrder)
	setBoolField(fields, 30, order.SweepToFill)
	setIntField(fields, 31, order.DisplaySize)
	setIntFieldWithZero(fields, 32, order.TriggerMethod)
	setBoolField(fields, 33, order.OutsideRth)
	setBoolField(fields, 34, order.Hidden)
	if order.DiscretionaryAmt != 0 {
		setFloatField(fields, 36, order.DiscretionaryAmt)
	}
	setStringField(fields, 37, order.GoodAfterTime)
	setStringField(fields, 38, order.GoodTillDate)
	setStringField(fields, 39, order.FaGroup)
	setStringField(fields, 40, order.FaMethod)
	setStringField(fields, 41, order.FaPercentage)
	setStringField(fields, 42, order.FaProfile)
	setStringField(fields, 43, order.ModelCode)
	setIntFieldWithZero(fields, 44, order.ShortSaleSlot)
	setStringField(fields, 45, order.DesignatedLocation)
	if order.ExemptCode != 0 {
		setIntFieldWithZero(fields, 46, order.ExemptCode)
	}
	setIntFieldWithZero(fields, 47, order.OcaType)
	setStringField(fields, 48, order.Rule80A)
	setStringField(fields, 49, order.SettlingFirm)
	setBoolField(fields, 50, order.AllOrNone)
	setIntField(fields, 51, order.MinQty)
	if order.PercentOffset != 0 {
		setFloatField(fields, 52, order.PercentOffset)
	}
	setBoolField(fields, 53, order.ETradeOnly)
	setBoolField(fields, 54, order.FirmQuoteOnly)
	if order.NbboPriceCap != 0 {
		setFloatField(fields, 55, order.NbboPriceCap)
	}
	setIntField(fields, 56, order.AuctionStrategy)
	if order.StartingPrice != 0 {
		setFloatField(fields, 57, order.StartingPrice)
	}
	if order.StockRefPrice != 0 {
		setFloatField(fields, 58, order.StockRefPrice)
	}
	if order.Delta != 0 {
		setFloatField(fields, 59, order.Delta)
	}
	if order.StockRangeLower != 0 {
		setFloatField(fields, 60, order.StockRangeLower)
	}
	if order.StockRangeUpper != 0 {
		setFloatField(fields, 61, order.StockRangeUpper)
	}
	setBoolField(fields, 62, order.OverridePercentageConstraints)
	if order.Volatility != 0 {
		setFloatField(fields, 63, order.Volatility)
	}
	setIntField(fields, 64, order.VolatilityType)
	setStringField(fields, 65, order.DeltaNeutralOrderType)
	if order.DeltaNeutralAuxPrice != 0 {
		setFloatField(fields, 66, order.DeltaNeutralAuxPrice)
	}
	setIntField(fields, 67, order.DeltaNeutralConID)
	setStringField(fields, 68, order.DeltaNeutralSettlingFirm)
	setStringField(fields, 69, order.DeltaNeutralClearingAccount)
	setStringField(fields, 70, order.DeltaNeutralClearingIntent)
	setStringField(fields, 71, order.DeltaNeutralOpenClose)
	setBoolField(fields, 72, order.DeltaNeutralShortSale)
	setIntField(fields, 73, order.DeltaNeutralShortSaleSlot)
	setStringField(fields, 74, order.DeltaNeutralDesignatedLocation)
	setIntField(fields, 75, order.ContinuousUpdate)
	setIntField(fields, 76, order.ReferencePriceType)
	if order.TrailStopPrice != 0 {
		setFloatField(fields, 77, order.TrailStopPrice)
	}
	if order.TrailingPercent != 0 {
		setFloatField(fields, 78, order.TrailingPercent)
	}
	if order.BasisPoints != 0 {
		setFloatField(fields, 79, order.BasisPoints)
	}
	setIntField(fields, 80, order.BasisPointsType)
	setIntField(fields, 81, order.ScaleInitLevelSize)
	setIntField(fields, 82, order.ScaleSubsLevelSize)
	if order.ScalePriceIncrement != 0 {
		setFloatField(fields, 83, order.ScalePriceIncrement)
	}
	if order.ScalePriceAdjustValue != 0 {
		setFloatField(fields, 84, order.ScalePriceAdjustValue)
	}
	setIntField(fields, 85, order.ScalePriceAdjustInterval)
	if order.ScaleProfitOffset != 0 {
		setFloatField(fields, 86, order.ScaleProfitOffset)
	}
	setBoolField(fields, 87, order.ScaleAutoReset)
	setIntField(fields, 88, order.ScaleInitPosition)
	setIntField(fields, 89, order.ScaleInitFillQty)
	setBoolField(fields, 90, order.ScaleRandomPercent)
	setStringField(fields, 91, order.HedgeType)
	setStringField(fields, 92, order.HedgeParam)
	setBoolField(fields, 93, order.OptOutSmartRouting)
	setStringField(fields, 94, order.ClearingAccount)
	setStringField(fields, 95, order.ClearingIntent)
	setBoolField(fields, 96, order.NotHeld)
	setBoolField(fields, placeOrderFieldWhatIf, order.WhatIf)
}

func setStringField(fields []string, idx int, value string) {
	if idx >= len(fields) || value == "" {
		return
	}
	fields[idx] = value
}

func setIntField(fields []string, idx int, value int) {
	if idx >= len(fields) || value == 0 {
		return
	}
	fields[idx] = strconv.Itoa(value)
}

func setIntFieldWithZero(fields []string, idx int, value int) {
	if idx >= len(fields) {
		return
	}
	fields[idx] = strconv.Itoa(value)
}

func setFloatField(fields []string, idx int, value float64) {
	if idx >= len(fields) {
		return
	}
	fields[idx] = strconv.FormatFloat(value, 'f', -1, 64)
}

func setBoolField(fields []string, idx int, value bool) {
	if idx >= len(fields) {
		return
	}
	if value {
		fields[idx] = "1"
	} else {
		fields[idx] = "0"
	}
}

// GetNextOrderID reserves the next broker order ID after TWS has supplied a
// nextValidId for the current socket. Request and order IDs share one local
// monotonic namespace because msgErrMsg/msg-204 multiplex both kinds through
// one integer field. Zero means nextValidId has not arrived or the signed
// 32-bit broker namespace is exhausted; callers must not send an order then.
func (c *Connection) GetNextOrderID() int {
	id, _, err := c.reserveNextOrderID()
	if err != nil {
		return 0
	}
	return id
}

// reserveNextOrderID returns both the reserved ID and the exact socket epoch
// that owned the reservation. The pair is read atomically with readiness so a
// caller can bind any later claim and write to the same socket generation.
func (c *Connection) reserveNextOrderID() (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.reserveNextOrderIDLocked()
}

func (c *Connection) reserveNextOrderIDForEpoch(expectedEpoch uint64) (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if epoch := c.brokerSessionEpoch.Load(); epoch != expectedEpoch {
		return 0, epoch, fmt.Errorf("%w: broker socket generation changed before order ID reservation", ErrBrokerIDNamespaceConflict)
	}
	return c.reserveNextOrderIDLocked()
}

func (c *Connection) reserveNextOrderIDLocked() (int, uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if !c.haveNextValidID || c.brokerIDExhausted {
		return 0, epoch, fmt.Errorf("broker order ID unavailable before nextValidId or after namespace exhaustion")
	}
	id := max(c.nextOrderID, c.reqIDSeq, c.orderIDFloor+1)
	if id <= 0 {
		id = 1
	}
	if id > maxProtoInt32 {
		c.brokerIDExhausted = true
		return 0, epoch, fmt.Errorf("broker order ID unavailable before nextValidId or after namespace exhaustion")
	}
	if id == maxProtoInt32 {
		c.brokerIDExhausted = true
	} else {
		c.nextOrderID = id + 1
	}
	c.reservedOrderIDs[id] = struct{}{}
	return id, epoch, nil
}

// raiseOrderIDFloor keeps every later order ID above floor. An order sent
// untransmitted may still sit in TWS under its ID, and a second placeOrder
// on that ID would change or transmit it; whether TWS counts such an order
// in nextValidId is unproven, so the client does not rely on it.
func (c *Connection) raiseOrderIDFloor(floor int) {
	if c == nil || floor <= 0 || floor >= maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	c.orderIDFloor = max(c.orderIDFloor, floor)
	c.reqIDMu.Unlock()
}

func (c *Connection) observeNextValidOrderID(id int) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	c.observeNextValidOrderIDLocked(id)
	c.reqIDMu.Unlock()
}

func (c *Connection) observeNextValidOrderIDAtEpoch(id int, epoch uint64) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != epoch {
		return
	}
	c.observeNextValidOrderIDLocked(id)
}

func (c *Connection) observeNextValidOrderIDLocked(id int) {
	c.haveNextValidID = true
	if id > c.nextOrderID {
		c.nextOrderID = id
	}
	if c.reqIDSeq > c.nextOrderID {
		c.nextOrderID = c.reqIDSeq
	}
}

func (c *Connection) resetOrderIDReadiness() {
	c.inboundEpochMu.Lock()
	defer c.inboundEpochMu.Unlock()
	// The canonical order is inbound generation then evidence. msgErr handling
	// holds the inbound read side while its side effects may take evidence read
	// locks; reversing these here creates a writer-preference deadlock when an
	// evidence writer is already queued.
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	// Epoch, readiness, and reservation provenance are one state transition.
	// Claims holding reqIDMu see either the complete old epoch or the complete
	// reset epoch, never a mixed combination.
	c.brokerSessionEpoch.Add(1)
	c.haveNextValidID = false
	clear(c.reservedOrderIDs)
	clear(c.reservedRequestIDs)
	clear(c.reportedOwnOrderIDs)
	clear(c.reportedOrderPermIDs)
	clear(c.modifyPreviewIDs)
	clear(c.modifyStatusUncertain)
	clear(c.modifyLocalIdentity)
	c.reqIDMu.Unlock()
	c.invalidateUnstampedObservationAuthority()
	c.mktDataTypeMu.Lock()
	clear(c.mktDataType)
	c.mktDataTypeMu.Unlock()
	c.lastHeartbeatNano.Store(0)
}

// invalidateUnstampedObservationAuthority clears every connection-local
// account, portfolio, quote-routing, and subscription-budget observation that
// lacks an exact socket epoch in its public contract. A reused AutoReconnect
// Connection therefore starts the successor session incomplete instead of
// briefly publishing the prior account/portfolio as current.
//
// Caller owns inboundEpochMu.W and the Connector evidence read lease.
func (c *Connection) invalidateUnstampedObservationAuthority() {
	c.portfolioProjectionMu.Lock()
	c.positionsMu.Lock()
	clear(c.positions)
	clear(c.positionsSnapshot)
	clear(c.positionsSnapshotResult)
	c.positionsSnapshotActive = false
	c.positionsMu.Unlock()
	c.portfolioStaging = nil
	c.portfolioStagingActive = false
	c.portfolioHealthMu.Lock()
	generation := c.portfolioHealth.ProjectionGeneration + 1
	c.portfolioHealth = PortfolioStreamHealth{ProjectionGeneration: generation}
	c.portfolioHealthMu.Unlock()
	c.portfolioProjectionMu.Unlock()

	c.accountMu.Lock()
	c.account = ""
	c.managedAccounts = nil
	clear(c.accountSummary)
	c.displayAccount = ""
	c.displayAccountValues = nil
	c.accountValueTimes = nil
	c.accountStreamReceipt = accountStreamReceipt{}
	clear(c.summarySnapshots)
	clear(c.retiredSummaryProbes)
	clear(c.currencyProbes)
	clear(c.retiredCurrencyProbes)
	c.accountMu.Unlock()
	c.summarySchedule.reset()

	c.aliasMu.Lock()
	clear(c.reqAlias)
	c.aliasMu.Unlock()
	c.optionContractMu.Lock()
	clear(c.optionContractCache)
	clear(c.optionChainPrewarmed)
	c.optionContractMu.Unlock()
	c.competingMu.Lock()
	c.competingLiveSession = false
	c.competingMu.Unlock()

	c.marketDataSlotsMu.Lock()
	heldSlots := len(c.marketDataSlots)
	clear(c.marketDataSlots)
	c.marketDataSlotsMu.Unlock()
	if c.rateLimiter != nil {
		for range heldSlots {
			c.rateLimiter.ReleaseMarketDataSlot()
		}
	}
}

// captureBrokerInstructionEpoch binds an instruction without an allocator
// claim (currently cancelOrder) to the exact ready socket generation at the
// authority handoff. The returned epoch must be carried to the wire check.
func (c *Connection) captureBrokerInstructionEpoch() (uint64, error) {
	if c == nil {
		return 0, fmt.Errorf("no active connection")
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	epoch := c.brokerSessionEpoch.Load()
	if !c.haveNextValidID {
		return epoch, fmt.Errorf("broker id namespace not ready for instruction send")
	}
	return epoch, nil
}

// BrokerSessionEpoch identifies the current monotonically advancing socket generation.
func (c *Connection) BrokerSessionEpoch() uint64 {
	if c == nil {
		return 0
	}
	return c.brokerSessionEpoch.Load()
}

// BrokerIDNamespaceReady reports whether nextValidId established the shared
// request/order correlation frontier for the current socket.
func (c *Connection) BrokerIDNamespaceReady() bool {
	if c == nil {
		return false
	}
	c.reqIDMu.Lock()
	ready := c.haveNextValidID && !c.brokerIDExhausted
	c.reqIDMu.Unlock()
	return ready
}

func (c *Connection) setOpenOrderSnapshotObserver(observer func(msgID int, fields []string, epoch uint64)) {
	c.openOrderObserverMu.Lock()
	c.openOrderObserver = observer
	c.openOrderObserverMu.Unlock()
}

func (c *Connection) observeInboundOrderIDAtEpoch(id int, expectedEpoch uint64) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		c.reqIDMu.Unlock()
		return
	}
	c.advanceBrokerIDPastLocked(id)
	c.reqIDMu.Unlock()
}

// ReportedOwnOrder is what the broker reported with an open order of this
// connection's client ID on the current socket generation: its permanent ID,
// account and order reference. Conflicted means the broker reported the same
// order ID twice with a different permanent ID, account or reference; such an
// ID is never claimed.
type ReportedOwnOrder struct {
	PermID     int
	Account    string
	OrderRef   string
	Conflicted bool
}

// OrderChangeIdentity names the open order an explicit-ID send changes, as
// the caller's records hold it: the broker's permanent ID, the account and
// the order reference. It never reaches the wire. An order ID this process
// did not place is claimed below the frontier only when the broker reported
// it on the bound socket generation with this permanent ID and account, and
// this reference when the caller names one (claimOrderIDLocked, under
// reqIDMu).
type OrderChangeIdentity struct {
	PermID   int
	Account  string
	OrderRef string
}

// matches reports whether the broker's report names the order the caller
// means to change.
func (r ReportedOwnOrder) matches(change *OrderChangeIdentity) bool {
	if change == nil || r.Conflicted || change.PermID <= 0 || r.PermID != change.PermID ||
		!strings.EqualFold(strings.TrimSpace(r.Account), strings.TrimSpace(change.Account)) {
		return false
	}
	// A report without a reference does not name an order that has one.
	want := strings.TrimSpace(change.OrderRef)
	return want == "" || strings.TrimSpace(r.OrderRef) == want
}

// observeReportedOwnOrderAtEpoch records an open order the broker reports for
// this connection's client ID, with its permanent ID and account, so a change
// of it may claim its ID below the frontier. With open orders downloaded on
// connection the broker reports every one a previous process placed; on
// 2026-10-20 the daemon could not resize its own stops after moving from TWS
// to IB Gateway because only orders this process placed counted as owned.
//
// Only exact reports count: a transmitted order (permanent ID set) of this
// client ID, not a what-if, naming an account, and the configured account
// when one is configured. Other clients' orders, which the Master API client
// also receives, never count. Nothing counts on a client-0 connection: TWS
// reports hand orders as client 0, so there a report cannot tell an order
// this client placed from one entered by hand. A second report of the same
// ID with another permanent ID or account marks it conflicted.
func (c *Connection) observeReportedOwnOrderAtEpoch(fields []string, expectedEpoch uint64) {
	if c.config == nil || c.config.ClientID == 0 {
		return
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if len(fields) > 1 && fields[1] != "protobuf" {
		ev, ok = legacyOpenOrderReport(fields, c.serverVersion)
	}
	if !ok || ev.Type != OrderLifecycleEventOpenOrder || ev.WhatIf || !ev.ClientIDPresent || ev.ClientID != c.config.ClientID ||
		ev.OrderID <= 0 || ev.OrderID > maxProtoInt32 || ev.PermID <= 0 {
		return
	}
	account := strings.TrimSpace(ev.Account)
	if account == "" {
		return
	}
	configured := strings.TrimSpace(c.config.Account)
	foreignAccount := configured != "" && !strings.EqualFold(configured, account)
	// Share the final wire guard's evidence interval. A report either lands
	// before the identity comparison or after that protected write finishes.
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		return
	}
	if c.reportedOwnOrderIDs == nil {
		c.reportedOwnOrderIDs = make(map[int]ReportedOwnOrder)
	}
	// A foreign-account report is only a non-authorizing tombstone. Keep it
	// until the socket epoch resets, so reversing two contradictory reports
	// cannot erase the conflict and accidentally grant ownership.
	conflicted := c.observeOrderPermIDLocked(ev.OrderID, ev.PermID)
	next := ReportedOwnOrder{PermID: ev.PermID, Account: account, OrderRef: strings.TrimSpace(ev.OrderRef), Conflicted: foreignAccount || conflicted}
	if prior, seen := c.reportedOwnOrderIDs[ev.OrderID]; seen && (prior.Conflicted || prior.PermID != next.PermID ||
		!strings.EqualFold(prior.Account, next.Account) || prior.OrderRef != next.OrderRef) {
		next.Conflicted = true
	}
	c.reportedOwnOrderIDs[ev.OrderID] = next
}

// A status cannot grant ownership, but a different positive permanent ID
// is negative identity evidence even when its matching openOrder is delayed.
func (c *Connection) observeReportedOrderStatusAtEpoch(fields []string, expectedEpoch uint64) previewStatusDisposition {
	if c.config == nil {
		return previewStatusOrdinary
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if !ok || ev.Type != OrderLifecycleEventStatus || ev.OrderID <= 0 || ev.OrderID > maxProtoInt32 ||
		(ev.ClientIDPresent && ev.ClientID != c.config.ClientID) {
		return previewStatusOrdinary
	}
	disposition := c.orderPreviewDisposition(ev.OrderID, expectedEpoch)
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		return previewStatusOrdinary
	}
	if c.modifyPreviewIDs[ev.OrderID] {
		disposition = previewStatusUncertain
	}
	// A later terminal/unknown status must win over an older working report
	// collected by recovery. Matching working statuses are normal snapshot data.
	if disposition == previewStatusUncertain || (c.modifyStatusUncertain[ev.OrderID] != 0 && ev.Status != "Submitted" && ev.Status != "PreSubmitted") {
		if c.modifyStatusUncertain == nil {
			c.modifyStatusUncertain = make(map[int]uint64)
		}
		c.modifyStatusSerial++
		c.modifyStatusUncertain[ev.OrderID] = c.modifyStatusSerial
	}
	// Omitted client identity cannot establish a permanent-ID contradiction.
	if c.config.ClientID != 0 && ev.ClientIDPresent && ev.PermID > 0 && c.observeOrderPermIDLocked(ev.OrderID, ev.PermID) {
		if report, exists := c.reportedOwnOrderIDs[ev.OrderID]; exists {
			report.Conflicted = true
			c.reportedOwnOrderIDs[ev.OrderID] = report
		}
	}
	return disposition
}

// observeOrderPermIDLocked never creates an ownership report. reqIDMu is
// held by the caller, and resetOrderIDReadiness clears the constraints.
func (c *Connection) observeOrderPermIDLocked(id, permID int) bool {
	if c.reportedOrderPermIDs == nil {
		c.reportedOrderPermIDs = make(map[int]int)
	}
	if prior, seen := c.reportedOrderPermIDs[id]; seen && prior != permID {
		c.reportedOrderPermIDs[id] = 0
		return true
	}
	c.reportedOrderPermIDs[id] = permID
	return false
}

// Legacy (pre-protobuf) openOrder layout, as IB's EDecoder reads it: a
// message version field below server version 145, then the order ID, eleven
// contract fields, action, quantity, type, limit, aux price, TIF, OCA group,
// account, open/close, origin, order reference, client ID and permanent ID.
const (
	minServerVerOrderContainer = 145
	legacyOpenOrderAccount     = 19
	legacyOpenOrderRef         = 22
	legacyOpenOrderClientID    = 23
	legacyOpenOrderPermID      = 24
)

// legacyOpenOrderReport reads the identity of a legacy openOrder frame (order
// ID, account, reference, client ID, permanent ID) for the inherited-order
// report, by the layout of serverVersion. Servers below protobuf (201) send
// these; Canary cannot place or change an order there, but it can cancel one,
// and a cancel of an order an earlier process placed needs the report.
// What-if responses are not told apart here; one has no permanent ID unless
// it previews a change of an order the broker already names, whose identity
// it then repeats.
func legacyOpenOrderReport(fields []string, serverVersion int) (OrderLifecycleEvent, bool) {
	if len(fields) == 0 || strings.TrimSpace(fields[0]) != strconv.Itoa(msgOpenOrder) {
		return OrderLifecycleEvent{}, false
	}
	start := 1
	if serverVersion < minServerVerOrderContainer {
		start = 2
	}
	if len(fields) <= start+legacyOpenOrderPermID {
		return OrderLifecycleEvent{}, false
	}
	clientID, err := strconv.Atoi(strings.TrimSpace(fields[start+legacyOpenOrderClientID]))
	if err != nil {
		return OrderLifecycleEvent{}, false
	}
	ev := OrderLifecycleEvent{
		Type:            OrderLifecycleEventOpenOrder,
		OrderID:         orderEventInt(fields[start]),
		Account:         strings.TrimSpace(fields[start+legacyOpenOrderAccount]),
		OrderRef:        strings.TrimSpace(fields[start+legacyOpenOrderRef]),
		ClientID:        clientID,
		ClientIDPresent: true,
		PermID:          orderEventInt(fields[start+legacyOpenOrderPermID]),
	}
	return ev, ev.OrderID > 0
}

// ReportedOwnOrder returns what the broker reported on the current socket
// generation with this client's open order id, and whether it reported it.
func (c *Connection) ReportedOwnOrder(id int) (ReportedOwnOrder, bool) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	reported, ok := c.reportedOwnOrderIDs[id]
	return reported, ok
}

// orderChangeWireGuard freezes the caller's intended identity and checks it
// after transport admission, while sendMessage holds the evidence barrier.
// Locally placed orders may precede their first report, but a contradictory
// report never permits a change, including one of this process's own orders.
func (c *Connection) orderChangeWireGuard(id int, epoch uint64, change *OrderChangeIdentity, locallyPlaced bool, next func() error) func() error {
	var want *OrderChangeIdentity
	if change != nil {
		copy := *change
		want = &copy
	}
	return func() error {
		if c.modifyStatusIsUncertain(id, epoch) {
			return fmt.Errorf("%w: order status changed during its preview; refresh open orders and preview again; no order sent", ErrBrokerIDNamespaceConflict)
		}
		report, reported := c.reportedOwnOrderAtEpoch(id, epoch)
		if want != nil && ((!reported && !locallyPlaced) || (reported && !report.matches(want))) {
			return fmt.Errorf("%w: broker report no longer identifies the order to change; no order sent", ErrBrokerIDNamespaceConflict)
		}
		if next != nil {
			return next()
		}
		return nil
	}
}

// reportedOwnOrderAtEpoch is ReportedOwnOrder for one socket generation: a
// caller bound to an earlier generation sees no report.
func (c *Connection) reportedOwnOrderAtEpoch(id int, epoch uint64) (ReportedOwnOrder, bool) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != epoch {
		return ReportedOwnOrder{}, false
	}
	reported, ok := c.reportedOwnOrderIDs[id]
	return reported, ok
}

func (c *Connection) advanceBrokerIDPastLocked(id int) {
	if id <= 0 {
		return
	}
	delete(c.reservedOrderIDs, id)
	delete(c.reservedRequestIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
}

func inboundOrderID(msgID int, fields []string) (int, bool) {
	if msgID != msgOpenOrder && msgID != msgOrderStatus {
		return 0, false
	}
	var raw string
	if len(fields) > 1 && fields[1] == "protobuf" {
		raw = summaryFieldValue(fields, "orderId=")
	} else {
		start := 1
		if len(fields) > 2 && isNumeric(fields[1]) && isNumeric(fields[2]) {
			start = 2
		}
		if len(fields) <= start {
			return 0, false
		}
		raw = fields[start]
	}
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	return id, err == nil && id > 0 && id <= maxProtoInt32
}

func parseNextValidOrderID(fields []string) (int, bool) {
	for _, idx := range []int{2, 1} {
		if idx >= len(fields) {
			continue
		}
		raw := strings.TrimSpace(fields[idx])
		if raw == "" {
			continue
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 {
			continue
		}
		return id, true
	}
	return 0, false
}

func (c *Connection) markWhatIfOrderID(orderID int) {
	if orderID <= 0 {
		return
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	if c.whatIfOrderIDs == nil {
		c.whatIfOrderIDs = make(map[int]struct{})
	}
	c.whatIfOrderIDs[orderID] = struct{}{}
}

func (c *Connection) clearWhatIfOrderID(orderID int) {
	if orderID <= 0 {
		return
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	delete(c.whatIfOrderIDs, orderID)
}

// IsWhatIfOrderID reports whether orderID is currently reserved for broker
// WhatIf evaluation callbacks rather than a working broker order.
func (c *Connection) IsWhatIfOrderID(orderID int) bool {
	if c == nil || orderID <= 0 {
		return false
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	_, ok := c.whatIfOrderIDs[orderID]
	return ok
}

// RequestMarketData subscribes to market data for a symbol within ctx.
func (c *Connection) RequestMarketData(ctx context.Context, symbol string) (int, error) {
	secType, exchange, currency, primaryExchange := classifySymbol(symbol)
	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	// For equities IBKR expects primary exchange blank unless explicitly requested.
	if contract.SecType == "STK" {
		contract.PrimaryExch = ""
	}

	return c.RequestMarketDataWithContract(ctx, contract, "100,101,104,106,165,221,233,236", false, false)
}

// RequestMarketDataWithContract issues reqMktData for contract within ctx.
func (c *Connection) RequestMarketDataWithContract(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool) (int, error) {
	return c.requestMarketDataWithContract(ctx, contract, genericTicks, snapshot, regulatorySnap, nil)
}

func (c *Connection) requestMarketDataWithContract(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, beforeSend func(reqID int) func()) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketData"); err != nil {
		return 0, err
	}
	if contract.Symbol == "" {
		return 0, fmt.Errorf("contract symbol is required for market data")
	}
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	if err := ensureASCII("symbol", contract.Symbol); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	// Copy the contract to avoid caller mutations affecting queued send.
	contractCopy := contract
	c.registerReqAlias(ctx, reqID, contractCopy)

	fields := c.buildReqMktDataFields(contractCopy, reqID, genericTicks, snapshot, regulatorySnap)
	msg := c.encodeMsg(fields...)

	owner := "quote"
	if contract.SecType == "OPT" {
		owner = "option_quote"
	}
	if err := c.acquireMarketDataSlot(ctx, reqID, owner); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	var cleanup func()
	if beforeSend != nil {
		cleanup = beforeSend(reqID)
	}

	marketLogger.Debugf("Requesting market data for %s (ReqID: %d, SecType: %s, Exchange: %s, Primary: %s, ConID: %d)",
		contractCopy.Symbol, reqID, contractCopy.SecType, contractCopy.Exchange, contractCopy.PrimaryExch, contractCopy.ConID)

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeMarketData); err != nil {
		if cleanup != nil {
			cleanup()
		}
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request market data: %w", err)
	}

	return reqID, nil
}

// requestMarketDataWithContractForEpoch is the exact-socket form used by
// broker-write previews. It binds both request-ID allocation and the final
// transport check to expectedEpoch, preventing reconnect-crossing requests.
func (c *Connection) requestMarketDataWithContractForEpoch(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, expectedEpoch uint64, beforeSend func(reqID int) func()) (int, error) {
	return c.requestMarketDataWithContractForEpochMode(ctx, contract, genericTicks, snapshot, regulatorySnap, expectedEpoch, true, 0, beforeSend)
}

// requestSharedMarketDataWithContractForEpoch is the reconnect-safe form used
// when a shared read subscription must be re-issued on its originating socket.
// Unlike broker-write evidence, a shared subscription may be replayed after reconnect.
func (c *Connection) requestSharedMarketDataWithContractForEpoch(ctx context.Context, contract Contract, genericTicks string, expectedEpoch uint64, beforeSend func(reqID int) func()) (int, error) {
	return c.requestMarketDataWithContractForEpochMode(ctx, contract, genericTicks, false, false, expectedEpoch, false, 0, beforeSend)
}

func (c *Connection) requestMarketDataWithContractForEpochMode(ctx context.Context, contract Contract, genericTicks string, snapshot bool, regulatorySnap bool, expectedEpoch uint64, requireExactContract bool, dataType int, beforeSend func(reqID int) func()) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketData"); err != nil {
		return 0, err
	}
	if requireExactContract && contract.ConID <= 0 && !isExplicitSessionFXContract(contract) {
		return 0, fmt.Errorf("exact market-data contract requires positive ConID or explicit CASH/IDEALPRO pair")
	}
	if contract.Symbol == "" {
		return 0, fmt.Errorf("contract symbol is required for market data")
	}
	if contract.Currency == "" {
		contract.Currency = "USD"
	}
	if err := ensureASCII("symbol", contract.Symbol); err != nil {
		return 0, err
	}
	reqID, epoch, err := c.reserveNextRequestIDForEpoch(expectedEpoch)
	if err != nil {
		return 0, err
	}
	if _, err := c.claimRequestIDForEpoch(reqID, epoch); err != nil {
		return 0, err
	}
	contractCopy := contract
	c.registerReqAlias(ctx, reqID, contractCopy)
	msg := c.encodeMsg(c.buildReqMktDataFields(contractCopy, reqID, genericTicks, snapshot, regulatorySnap)...)
	owner := "epoch_quote"
	if contract.SecType == "OPT" {
		owner = "option_quote"
	}
	if err := c.acquireMarketDataSlotForEpoch(ctx, reqID, expectedEpoch, owner); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	var cleanup func()
	if beforeSend != nil {
		cleanup = beforeSend(reqID)
	}
	if err := c.sendMessageWithMarketDataMode(ctx, msg, RequestTypeMarketData, expectedEpoch, true, nil, dataType); err != nil {
		if cleanup != nil {
			cleanup()
		}
		c.releaseMarketDataSlotAtEpoch(reqID, expectedEpoch)
		return 0, fmt.Errorf("failed to request exact market data: %w", err)
	}
	return reqID, nil
}

func (c *Connection) requireServerVersion(method string) error {
	if c.serverVersion == 0 {
		return fmt.Errorf("%s: server version not negotiated", method)
	}
	if c.serverVersion < minServerVersionRequired {
		return fmt.Errorf("%s: server version %d is too old (minimum: %d)", method, c.serverVersion, minServerVersionRequired)
	}
	return nil
}

func (c *Connection) buildReqMktDataFields(contract Contract, reqID int, genericTicks string, snapshot bool, regulatorySnap bool) []any {
	// All fields required for serverVersion >= 124
	// Per official IBKR API reqMktData message version 11

	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}

	multiplierField := ""
	if contract.Multiplier != 0 {
		multiplierField = strconv.Itoa(contract.Multiplier)
	}

	fields := []any{
		reqMktData,
		11, // message version
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField,
		contract.Right,
		multiplierField,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
	}

	if contract.SecType == "BAG" {
		fields = append(fields, 0) // combo legs count
	}

	fields = append(fields,
		false, // deltaNeutral
		genericTicks,
		snapshot,
		regulatorySnap,
		"", // mktDataOptions (chart options)
	)

	return fields
}

// optionContractKey is the canonical OPRA-style identifier for an OPT
// contract inside the in-memory cache AND the persisted contracts.json.
// The five-field shape (symbol | trading class | expiry | strike | right)
// is load-bearing for SPX/SPXW: a third-Friday SPX-class AM-settled
// contract and the third-Friday SPXW-class PM-settled contract share
// expiry, strike, and right but are different ConIDs with different
// settlement times. Without the trading-class qualifier they collide
// in the cache and the gamma compute mis-prices half a day of TTE on
// the losing leg.
//
// Trading class is uppercased and trimmed for parity with the symbol /
// right handling. Empty class renders as a literal empty segment
// (`SPY||20260521|500.000000|C`), which is the v3-on-disk shape for
// entries migrated forward from v2 files (v2 didn't carry the class).
// Distinct from an explicit `SPY|SPY|...` because the connector always
// fills in TradingClass for OPT contracts, so the empty-class slot is
// only ever populated by the v2-read migration.
func optionContractKey(symbol, tradingClass, expiry string, strike float64, right string) string {
	return strings.ToUpper(strings.TrimSpace(symbol)) + "|" +
		strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" +
		strings.TrimSpace(expiry) + "|" +
		strconv.FormatFloat(strike, 'f', 6, 64) + "|" +
		strings.ToUpper(strings.TrimSpace(right))
}

func optionPrewarmKey(symbol, tradingClass, expiry string) string {
	return strings.ToUpper(strings.TrimSpace(symbol)) + "|" +
		strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" +
		strings.TrimSpace(expiry)
}

func applyContractDetailLite(detail ContractDetailsLite, contract *Contract) {
	if contract == nil {
		return
	}
	optionPrimaryHint := ""
	if strings.EqualFold(contract.SecType, "OPT") {
		optionPrimaryHint = optionUnderlyingPrimaryExchangeHint(contract.Symbol)
	}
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
	}
	if detail.TradingClass != "" {
		contract.TradingClass = detail.TradingClass
	}
	if optionPrimaryHint != "" {
		// Cached OPT details can contain the option listing venue as
		// PrimaryExch; during contract resolution SPY-style stock
		// options still want the underlying chain source hint. The
		// market-data request normalizer clears this field again once
		// a concrete option ConID is known.
		contract.PrimaryExch = optionPrimaryHint
	}
}

func normalizeResolvedOptionMarketDataContract(contract *Contract) {
	if contract == nil || !strings.EqualFold(contract.SecType, "OPT") || contract.ConID == 0 {
		return
	}
	// PrimaryExch is useful while resolving stock-option contracts
	// (SPY wants SMART+ARCA before falling back to venue routes). Once
	// a concrete option ConID is known, carrying the underlying primary
	// into reqMktData can make the gateway reject otherwise valid SPY
	// contracts with code 200. The ConID + option exchange/tradingClass
	// is the identity for the market-data request.
	contract.PrimaryExch = ""
}

// RequestHistoricalData submits an HMDS request for historical data and
// honors ctx while waiting for rate-limiter admission. The beforeSend
// callback is invoked after the reqID is allocated but before the message is
// sent, allowing callers to register tracking state safely. The parameter
// list past whatToShow mirrors the reqHistoricalData wire message
// field-for-field (useRTH, includeExpired, formatDate, keepUpToDate).
func (c *Connection) RequestHistoricalData(ctx context.Context, contract Contract, endDateTime, duration, barSize, whatToShow string, useRTH bool, includeExpired bool, formatDate int, keepUpToDate bool, beforeSend func(int)) (int, error) {
	return c.requestHistoricalDataWithIDGuard(ctx, contract, endDateTime, duration, barSize, whatToShow, useRTH, includeExpired, formatDate, keepUpToDate, nil, beforeSend)
}

// requestHistoricalDataWithIDGuard is the narrow internal form used when a
// caller needs an additional request-ID ownership guard around the shared
// monotonic broker namespace. The guard is bounded; it never guesses from
// broker prose or silently sends an id that the caller rejected.
func (c *Connection) requestHistoricalDataWithIDGuard(ctx context.Context, contract Contract, endDateTime, duration, barSize, whatToShow string, useRTH bool, includeExpired bool, formatDate int, keepUpToDate bool, requestIDAllowed func(int) bool, beforeSend func(int)) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestHistoricalData"); err != nil {
		return 0, err
	}

	// Defensive assertion: Prevent byte-shift MART/BOE errors by blocking conID=0 requests
	// at the protocol encoder level. This is the third layer of defense (after guards in
	// FetchHistoricalDailyBars:2532 and fetchHistoricalWithContract:2668).
	if contract.ConID == 0 {
		ibkrLogger.Errorf("[cid=%d] PROTOCOL VIOLATION: attempted historical request with conID=0 for symbol=%s exchange=%s (would cause MART byte-shift error at IBKR gateway)",
			c.config.ClientID, contract.Symbol, contract.Exchange)
		return 0, fmt.Errorf("PROTOCOL VIOLATION: attempted historical request with conID=0 for symbol=%s exchange=%s (would cause MART byte-shift error at IBKR gateway)",
			contract.Symbol, contract.Exchange)
	}

	duration = normalizeHistoricalDuration(duration)

	reqID, err := c.reserveRequestID(requestIDAllowed)
	if err != nil {
		return 0, err
	}

	multiplier := ""
	if contract.Multiplier != 0 {
		multiplier = strconv.Itoa(contract.Multiplier)
	}

	// Handle strike field: IB API expects empty string (not "0") for non-option contracts
	strikeField := ""
	if contract.Strike != 0 {
		strikeField = strconv.FormatFloat(contract.Strike, 'f', -1, 64)
	}

	fields := make([]any, 0, 34)
	fields = append(fields,
		reqHistoricalData,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		strikeField, // use empty string for stocks/indices, actual value for options
		contract.Right,
		multiplier,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass, // Always sent (MIN_SERVER_VER_TRADING_CLASS=68 < 124)
	)

	fields = append(fields, includeExpired)
	if contract.SecIDType != "" || contract.SecID != "" {
		fields = append(fields, contract.SecIDType, contract.SecID)
	}

	fields = append(fields,
		endDateTime,
		barSize,    // IBKR API encodes barSizeSetting before durationStr (see twsapi v10)
		duration,   // durationStr follows barSizeSetting
		useRTH,     // useRTH flag is encoded before whatToShow
		whatToShow, // whatToShow string must follow useRTH
		formatDate,
	)

	if contract.SecType == "BAG" {
		fields = append(fields, 0) // combo legs count (unsupported)
	}

	// Always sent for serverVersion >= 124
	fields = append(fields, keepUpToDate)

	// Always sent (MIN_SERVER_VER_LINKING=70 < 124)
	fields = append(fields, "") // chart options (unused)

	msg := c.encodeMsg(fields...)

	// Enhanced diagnostics: Log contract details when wire hex logging is enabled
	// This helps diagnose byte-shift issues (MART/BOE errors)
	if c.logWireHex {
		wireLogger.Debugf("[cid=%d] Historical reqID=%d conID=%d symbol=%s exchange=%s primary=%s fields=%d msgLen=%d",
			c.config.ClientID, reqID, contract.ConID, contract.Symbol, contract.Exchange, contract.PrimaryExch, len(fields), len(msg))
	}

	if beforeSend != nil {
		beforeSend(reqID)
	}

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeHistorical); err != nil {
		return 0, fmt.Errorf("failed to request historical data: %w", err)
	}

	return reqID, nil
}

// normalizeHistoricalDuration coerces legacy day-based durations into IBKR-compliant
// year tokens above the 365-day limit, preventing IBKR error 321.
func normalizeHistoricalDuration(duration string) string {
	parts := strings.Fields(strings.TrimSpace(duration))
	if len(parts) != 2 {
		return duration
	}

	value, err := strconv.Atoi(parts[0])
	if err != nil || value <= 0 {
		return duration
	}

	unit := strings.ToUpper(parts[1])
	switch unit {
	case "D", "DAY", "DAYS":
		if value > 365 {
			return formatHistoricalDuration(value)
		}
		return fmt.Sprintf("%d D", value)
	default:
		return duration
	}
}

// CancelHistoricalData cancels an active historical request and honors ctx
// while waiting for rate-limiter admission.
func (c *Connection) CancelHistoricalData(ctx context.Context, reqID int) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("historical request ID must be a positive signed 32-bit integer")
	}
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	msg := c.encodeMsg(cancelHistoricalData, 1, reqID)
	return c.sendMessageWithTypeContext(ctx, msg, RequestTypeHistorical)
}

// RequestSecDefOptParams issues msg 78 (reqSecDefOptParams) to enumerate the
// option chain (expirations + strikes) for an underlying. The IBKR wire format
// (verified against ibapi.client.EClient.reqSecDefOptParams) has no version
// field — six total fields: msgID, reqID, underlyingSymbol, futFopExchange
// (empty for STK options), underlyingSecType, underlyingConId. The beforeSend
// callback runs after the reqID is allocated but before the message hits the
// wire so callers can register their per-request handler atomically.
func (c *Connection) RequestSecDefOptParams(underlyingSymbol, futFopExchange, underlyingSecType string, underlyingConId int, beforeSend func(int)) (int, error) {
	return c.requestSecDefOptParamsContext(context.Background(), underlyingSymbol, futFopExchange, underlyingSecType, underlyingConId, beforeSend)
}

func (c *Connection) requestSecDefOptParamsContext(ctx context.Context, underlyingSymbol, futFopExchange, underlyingSecType string, underlyingConId int, beforeSend func(int)) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if underlyingConId == 0 {
		return 0, fmt.Errorf("reqSecDefOptParams: underlying conID required")
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	msg := c.encodeMsg(
		reqSecDefOptParams,
		reqID,
		underlyingSymbol,
		futFopExchange,
		underlyingSecType,
		underlyingConId,
	)

	if beforeSend != nil {
		beforeSend(reqID)
	}

	if err := c.sendMessageWithTypeContext(ctx, msg, RequestTypeGeneral); err != nil {
		return 0, fmt.Errorf("failed to request sec def opt params: %w", err)
	}
	return reqID, nil
}

// RequestMarketDataWithPrimary subscribes to market data with an explicit
// primary-exchange hint, with ctx bounding contract resolution.
func (c *Connection) RequestMarketDataWithPrimary(ctx context.Context, symbol string, primaryExchange string) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestMarketDataWithPrimary"); err != nil {
		return 0, err
	}
	if err := ensureASCII("symbol", symbol); err != nil {
		return 0, err
	}
	if err := ensureASCII("primary exchange", primaryExchange); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	// Determine security type and base exchange based on symbol
	secType, exchange, currency, primaryHint := classifySymbol(symbol)
	if primaryExchange == "" {
		primaryExchange = primaryHint
	}

	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	// Dual-class shares (BRK.B, BF.B) translate to IBKR's space-form
	// before going on the wire — see dualClassWireSymbol.
	wireSymbol := dualClassWireSymbol(symbol)
	if base, _, ok := FxPair(symbol); ok {
		wireSymbol = base
	}

	contract := Contract{
		Symbol:       wireSymbol,
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	msg := c.encodeMsg(c.buildReqMktDataFields(contract, reqID, "100,101,104,106,165,221,233,236", false, false)...)

	if err := c.acquireMarketDataSlot(ctx, reqID, "primary_quote"); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}
	marketLogger.Debugf("Requesting market data for %s (ReqID: %d, SecType: %s, Exch: %s, Primary: %s)",
		symbol, reqID, secType, exchange, contract.PrimaryExch)

	if err := c.sendMessageWithType(msg, RequestTypeMarketData); err != nil {
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request market data: %w", err)
	}
	return reqID, nil
}

// RequestOptionsMarketData subscribes to market data for an option contract.
// ctx cancellation aborts the contract-resolution round trip, which would
// otherwise block up to 5 s × N exchange attempts even if the caller has
// already given up.
func (c *Connection) RequestOptionsMarketData(ctx context.Context, symbol string, expiry string, strike float64, right string) (int, error) {
	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	if err := c.requireServerVersion("RequestOptionsMarketData"); err != nil {
		return 0, err
	}

	reqID, err := c.nextRequestID()
	if err != nil {
		return 0, err
	}

	secType := "OPT"
	exchange := "SMART"
	primaryExchange := "CBOE"
	if hint := optionUnderlyingPrimaryExchangeHint(symbol); hint != "" {
		primaryExchange = hint
	}
	currency := "USD"

	expiryFormatted := expiry
	if len(expiry) == 10 && strings.Contains(expiry, "-") {
		expiryFormatted = strings.ReplaceAll(expiry, "-", "")
	}

	localSymbol, tradingClassHint := contractDisplayHints(symbol, secType)

	contract := Contract{
		Symbol:       symbol,
		SecType:      secType,
		Expiry:       expiryFormatted,
		Strike:       strike,
		Right:        strings.ToUpper(right),
		Multiplier:   100,
		Exchange:     exchange,
		PrimaryExch:  primaryExchange,
		Currency:     currency,
		LocalSymbol:  localSymbol,
		TradingClass: tradingClassHint,
	}

	if err := c.resolveOptionContract(ctx, &contract, 5*time.Second); err != nil {
		return 0, fmt.Errorf("resolve option contract failed: %w", err)
	}
	normalizeResolvedOptionMarketDataContract(&contract)

	msg := c.encodeMsg(c.buildReqMktDataFields(contract, reqID, "100,101,104,106,221,236", false, false)...)

	if err := c.acquireMarketDataSlot(ctx, reqID, "option_quote"); err != nil {
		return 0, fmt.Errorf("market data subscription limit reached: %w", err)
	}

	marketLogger.Infof("Requesting options market data for %s %s %.2f %s (ReqID: %d)",
		symbol, expiryFormatted, strike, right, reqID)

	if err := c.sendMessageWithType(msg, RequestTypeMarketData); err != nil {
		c.releaseMarketDataSlot(reqID)
		return 0, fmt.Errorf("failed to request options market data: %w", err)
	}

	return reqID, nil
}

func (c *Connection) resolveOptionContract(ctx context.Context, contract *Contract, timeout time.Duration) error {
	if contract == nil {
		return fmt.Errorf("option contract is nil")
	}
	if contract.ConID != 0 {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	if c.applyCachedOptionContract(contract) {
		return nil
	}

	var lastErr error
	for _, att := range optionContractResolutionAttempts(*contract) {
		if err := ctx.Err(); err != nil {
			return err
		}
		detail, err := c.fetchOptionContractDetail(ctx, att.Contract, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			continue
		}
		if detail == nil || detail.ConID == 0 {
			lastErr = fmt.Errorf("contract details unavailable for option %s %s %.2f%s (exchange=%s)", contract.Symbol, contract.Expiry, contract.Strike, contract.Right, att.Label)
			continue
		}

		key := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
		applyContractDetailLite(*detail, contract)

		c.optionContractMu.Lock()
		c.optionContractCache[key] = *detail
		c.optionContractMu.Unlock()
		return nil
	}

	if lastErr != nil {
		return lastErr
	}

	return fmt.Errorf("contract details unavailable for option %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
}

func (c *Connection) applyCachedOptionContract(contract *Contract) bool {
	if c == nil || contract == nil {
		return false
	}
	key := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
	c.optionContractMu.RLock()
	cached, ok := c.optionContractCache[key]
	c.optionContractMu.RUnlock()
	if !ok || cached.ConID == 0 {
		return false
	}
	applyContractDetailLite(cached, contract)
	return true
}

type optionContractRouteAttempt struct {
	Contract Contract
	Label    string
}

func optionContractResolutionAttempts(contract Contract) []optionContractRouteAttempt {
	attempts := []optionContractRouteAttempt{{Contract: contract, Label: optionContractRouteLabel(contract)}}

	if contract.PrimaryExch != "" && !strings.EqualFold(contract.Exchange, contract.PrimaryExch) {
		alt := contract
		alt.Exchange = contract.PrimaryExch
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	if !strings.EqualFold(contract.Exchange, "CBOE") {
		alt := contract
		alt.Exchange = "CBOE"
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	if !strings.EqualFold(contract.Exchange, "SMART") {
		alt := contract
		alt.Exchange = "SMART"
		alt.PrimaryExch = ""
		attempts = append(attempts, optionContractRouteAttempt{Contract: alt, Label: optionContractRouteLabel(alt)})
	}

	seen := make(map[string]struct{})
	dedup := make([]optionContractRouteAttempt, 0, len(attempts))
	for _, att := range attempts {
		key := strings.ToUpper(att.Contract.Exchange) + "|" + strings.ToUpper(att.Contract.PrimaryExch)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		dedup = append(dedup, att)
	}
	return dedup
}

func optionContractRouteLabel(contract Contract) string {
	exchange := strings.ToUpper(strings.TrimSpace(contract.Exchange))
	primary := strings.ToUpper(strings.TrimSpace(contract.PrimaryExch))
	if primary == "" {
		return exchange
	}
	return exchange + "+" + primary
}

// fetchContractDetailFirst returns the first contractData frame the gateway
// emits for the request — enough for venue facts like MinTick that are
// identical across candidate routes. Option resolution needs the
// candidate-preference logic in fetchOptionContractDetail instead.
func (c *Connection) fetchContractDetailFirst(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	detailsCh := make(chan ContractDetailsLite, 1)
	serverVersion := c.serverVersion
	reqID, err := c.nextRequestID()
	if err != nil {
		return nil, err
	}
	dataHandlerID := c.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			default:
			}
		}
	})
	defer c.UnregisterHandler(msgContractData, dataHandlerID)

	if err := c.sendContractDetailsRequest(contract, reqID); err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case detail := <-detailsCh:
		return &detail, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("contract details timeout for %s", contract.Symbol)
	}
}

func (c *Connection) fetchOptionContractDetail(ctx context.Context, contract Contract, timeout time.Duration) (*ContractDetailsLite, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	detailsCh := make(chan ContractDetailsLite, 8)
	// The end marker is buffered so a waiter busy with the last detail still
	// sees it; stopCh releases the reader instead of dropping queued details.
	doneCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	defer close(stopCh)

	serverVersion := c.serverVersion
	reqID, err := c.nextRequestID()
	if err != nil {
		return nil, err
	}

	dataHandlerID := c.RegisterHandler(msgContractData, func(fields []string) {
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			case <-stopCh:
			}
		}
	})

	endHandlerID := c.RegisterHandler(msgContractDataEnd, func(fields []string) {
		if len(fields) < 3 {
			return
		}
		if id, err := strconv.Atoi(fields[2]); err == nil && id == reqID {
			select {
			case doneCh <- struct{}{}:
			default:
			}
		}
	})

	err = c.sendContractDetailsRequestContext(ctx, contract, reqID)
	if err != nil {
		c.UnregisterHandler(msgContractData, dataHandlerID)
		c.UnregisterHandler(msgContractDataEnd, endHandlerID)
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	defer c.UnregisterHandler(msgContractData, dataHandlerID)
	defer c.UnregisterHandler(msgContractDataEnd, endHandlerID)

	var selected *ContractDetailsLite
	prefer := func(candidate ContractDetailsLite) bool {
		if !optionDetailMatchesRequest(candidate, contract) {
			return false
		}
		if selected == nil {
			return true
		}
		// Prefer details that match the requested exchange or primary.
		if !strings.EqualFold(selected.Exchange, contract.Exchange) && strings.EqualFold(candidate.Exchange, contract.Exchange) {
			return true
		}
		if !strings.EqualFold(selected.PrimaryExch, contract.PrimaryExch) && strings.EqualFold(candidate.PrimaryExch, contract.PrimaryExch) {
			return true
		}
		return false
	}

	for {
		select {
		case detail := <-detailsCh:
			if prefer(detail) {
				// copy
				d := detail
				selected = &d
			}
		case <-doneCh:
			for _, detail := range drainQueuedContractDetails(detailsCh, nil) {
				if prefer(detail) {
					d := detail
					selected = &d
				}
			}
			if selected != nil {
				return selected, nil
			}
			return nil, fmt.Errorf("contract details unavailable for option %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
		case <-timer.C:
			return nil, fmt.Errorf("timeout waiting for option contract details for %s %s %.2f%s", contract.Symbol, contract.Expiry, contract.Strike, contract.Right)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func optionDetailMatchesRequest(candidate ContractDetailsLite, contract Contract) bool {
	if candidate.ConID == 0 {
		return false
	}
	requestedClass := strings.TrimSpace(contract.TradingClass)
	if requestedClass != "" && !strings.EqualFold(candidate.TradingClass, requestedClass) {
		return false
	}
	return true
}

// ContractDetailsRequestError preserves a terminal broker code from an option
// prewarm route without exposing broker-provided free text.
type ContractDetailsRequestError struct {
	Code int
}

// Error describes the failed contract-details request and its broker code.
func (e *ContractDetailsRequestError) Error() string {
	return fmt.Sprintf("contract details request failed (IBKR %d)", e.Code)
}

// PrewarmOptionChainResult reports per-expiry outcome of a bulk prewarm:
// the number of contracts cached and the round-trip duration. Useful for
// the daemon-side caller to surface in logs.
type PrewarmOptionChainResult struct {
	Expiry string
	// Listed counts distinct validated contracts returned, including warm entries.
	Listed int
	// Cached counts new inserts only.
	Cached  int
	Dropped int
	Elapsed time.Duration
	Err     error
}

// PrewarmOptionChain bulk-resolves an option chain by issuing partial-contract
// reqContractDetails per expiration (no strike, no right), trying the
// option-resolution routes in turn until one lists contracts, and storing the
// returned contracts in the option-contract cache. This is the technique TWS
// uses internally to populate a chain instantly: IBKR's reqContractDetails
// returns every listed strike × C/P for a given symbol, expiry, and trading
// class in one burst. That costs a round trip per expiry and route instead of
// one per leg, and it sidesteps the IBKR per-account reqContractDetails
// throttle that per-leg resolution runs into. Expiries run concurrently, gated
// by a semaphore (4) to avoid bursting the gateway. Failures are localised —
// one timed-out expiry does not fail the others; tradingClass disambiguates
// classes. It returns one result per expiry; timeout bounds each request, and
// zero or less means 30 seconds.
func (c *Connection) PrewarmOptionChain(
	ctx context.Context,
	symbol string,
	expiries []string,
	tradingClass string,
	timeout time.Duration,
) []PrewarmOptionChainResult {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	results := make([]PrewarmOptionChainResult, len(expiries))
	if len(expiries) == 0 {
		return results
	}

	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, exp := range expiries {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i] = PrewarmOptionChainResult{Expiry: exp, Err: ctx.Err()}
				return
			}
			defer func() { <-sem }()

			start := time.Now()
			counts, err := c.prewarmOneExpiry(ctx, symbol, exp, tradingClass, timeout)
			if err == nil && counts.dropped == 0 && counts.listed > 0 {
				c.optionContractMu.Lock()
				if c.optionChainPrewarmed == nil {
					c.optionChainPrewarmed = make(map[string]struct{})
				}
				c.optionChainPrewarmed[optionPrewarmKey(symbol, tradingClass, exp)] = struct{}{}
				c.optionContractMu.Unlock()
			}
			results[i] = PrewarmOptionChainResult{
				Expiry:  exp,
				Listed:  counts.listed,
				Cached:  counts.cached,
				Dropped: counts.dropped,
				Elapsed: time.Since(start),
				Err:     err,
			}
		})
	}
	wg.Wait()
	return results
}

type prewarmCounts struct{ listed, cached, dropped int }

// prewarmOneExpiry leaves strike and right empty so IBKR returns the whole expiry.
func (c *Connection) prewarmOneExpiry(ctx context.Context, symbol, expiry, tradingClass string, timeout time.Duration) (prewarmCounts, error) {
	contract := Contract{Symbol: symbol, SecType: "OPT", Expiry: expiry, Exchange: "SMART", PrimaryExch: optionUnderlyingPrimaryExchangeHint(symbol), Currency: "USD", Multiplier: 100, TradingClass: tradingClass}
	attempts := optionContractResolutionAttempts(contract)
	labels := make([]string, 0, len(attempts))
	var lastErr error
	for _, att := range attempts {
		if err := ctx.Err(); err != nil {
			return prewarmCounts{}, err
		}
		start := time.Now()
		counts, err := c.prewarmOneExpiryAttempt(ctx, att.Contract, timeout)
		outcome := "empty"
		if err != nil {
			outcome = err.Error()
		} else if counts.listed > 0 {
			outcome = "complete"
		}
		labels = append(labels, fmt.Sprintf("%s[%s: %s]", att.Label, time.Since(start).Round(time.Millisecond), outcome))
		// Partial results remain explicitly incomplete. Never claim a complete
		// expiry merely because some entries were inserted before a timeout.
		if counts.listed > 0 || counts.dropped > 0 {
			return counts, err
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return prewarmCounts{}, fmt.Errorf("prewarm %s %s class=%s route attempts %s: %w", symbol, expiry, tradingClass, strings.Join(labels, ","), lastErr)
	}
	return prewarmCounts{}, fmt.Errorf("prewarm %s %s class=%s returned zero contract details across route attempts %s", symbol, expiry, tradingClass, strings.Join(labels, ","))
}

func (c *Connection) prewarmOneExpiryAttempt(ctx context.Context, contract Contract, timeout time.Duration) (prewarmCounts, error) {
	detailsCh := make(chan ContractDetailsLite, 16_384)
	// One terminal outcome, retained even when it arrives during the send or
	// while the consumer is flushing data. Duplicate ends cannot block input.
	terminal := make(chan error, 1)
	finish := func(err error) {
		select {
		case terminal <- err:
		default:
		}
	}
	var dropped atomic.Int32
	serverVersion := c.serverVersion
	reqID, epoch, err := c.reserveNextRequestIDForEpoch(c.BrokerSessionEpoch())
	if err != nil {
		return prewarmCounts{}, err
	}
	dataHandlerID := c.RegisterHandlerAtEpoch(msgContractData, func(fields []string, received uint64) {
		if received != epoch {
			return
		}
		if lite, ok := parseContractDetailsLite(fields, reqID, serverVersion); ok {
			select {
			case detailsCh <- *lite:
			default:
				dropped.Add(1)
			}
		}
	})
	endHandlerID := c.RegisterHandlerAtEpoch(msgContractDataEnd, func(fields []string, received uint64) {
		if received != epoch || len(fields) < 3 {
			return
		}
		if id, err := strconv.Atoi(fields[2]); err == nil && id == reqID {
			finish(nil)
		}
	})
	reject := func(id, code int) {
		if id != reqID {
			return
		}
		switch code {
		case 200, 320, 321, 322, 354, 502, 503, 504:
			finish(&ContractDetailsRequestError{Code: code})
		}
	}
	errorHandlerID := c.RegisterHandlerAtEpoch(msgErrMsg, func(fields []string, received uint64) {
		if received != epoch || len(fields) < 4 {
			return
		}
		id, idErr := strconv.Atoi(fields[2])
		code, codeErr := strconv.Atoi(fields[3])
		if idErr == nil && codeErr == nil {
			reject(id, code)
		}
	})
	noticeHandlerID := c.RegisterHandlerAtEpoch(msgSystemNotification, func(fields []string, received uint64) {
		if received != epoch || len(fields) < 2 {
			return
		}
		if note, err := parseSystemNotificationPayload([]byte(fields[1])); err == nil {
			reject(int(note.tickerID), note.code)
		}
	})
	defer c.UnregisterHandler(msgContractData, dataHandlerID)
	defer c.UnregisterHandler(msgContractDataEnd, endHandlerID)
	defer c.UnregisterHandler(msgErrMsg, errorHandlerID)
	defer c.UnregisterHandler(msgSystemNotification, noticeHandlerID)
	if err := c.sendContractDetailsRequestForEpoch(ctx, contract, reqID, epoch); err != nil {
		return prewarmCounts{}, fmt.Errorf("send reqContractDetails: %w", err)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var counts prewarmCounts
	seen := map[string]bool{}
	flush := func(d ContractDetailsLite) {
		if !optionDetailMatchesRequest(d, contract) {
			return
		}
		key := optionContractKey(contract.Symbol, d.TradingClass, contract.Expiry, d.Strike, d.Right)
		d, err := normalizeCurrentOptionDetail(key, d)
		if err != nil || seen[key] {
			return
		}
		// A retired response cannot repopulate a successor's resolution cache.
		c.inboundEpochMu.RLock()
		defer c.inboundEpochMu.RUnlock()
		if c.BrokerSessionEpoch() != epoch {
			return
		}
		seen[key] = true
		counts.listed++
		c.optionContractMu.Lock()
		defer c.optionContractMu.Unlock()
		if existing, ok := c.optionContractCache[key]; ok && existing.ConID != 0 {
			return
		}
		c.optionContractCache[key] = d
		counts.cached++
	}
	drain := func() {
		for {
			select {
			case d := <-detailsCh:
				flush(d)
			default:
				return
			}
		}
	}
	result := func(err error) (prewarmCounts, error) {
		drain()
		counts.dropped = int(dropped.Load())
		if c.BrokerSessionEpoch() != epoch {
			err = fmt.Errorf("broker socket generation changed during prewarm")
		}
		if err == nil && counts.dropped > 0 {
			err = fmt.Errorf("prewarm truncated after dropping %d contractData frames", counts.dropped)
		}
		return counts, err
	}
	for {
		select {
		case d := <-detailsCh:
			flush(d)
		case err := <-terminal:
			return result(err)
		case <-timer.C:
			return result(fmt.Errorf("prewarm timeout after %s", timeout))
		case <-ctx.Done():
			return result(ctx.Err())
		}
	}
}

// CancelMarketData cancels the market-data subscription identified by reqID.
func (c *Connection) CancelMarketData(reqID int) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("market-data request ID must be a positive signed 32-bit integer")
	}
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	return c.cancelMarketDataForEpoch(context.Background(), reqID, c.BrokerSessionEpoch())
}

func (c *Connection) cancelMarketDataForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("market-data request ID must be a positive signed 32-bit integer")
	}
	msg := c.encodeMsg(cancelMktData, 1, reqID)
	err := c.sendMessageWithTypeContextForEpoch(ctx, msg, RequestTypeMarketDataCancel, epoch, true)
	if err == nil {
		c.releaseMarketDataSlotAtEpoch(reqID, epoch)
	}
	return err
}

// releaseMarketDataLineForEpoch is cancelMarketDataForEpoch for a caller that
// has already dropped its record of the line: nobody else can cancel it, so a
// cancel that fails stays owed (settleMarketDataCancel). A caller that keeps
// its record on failure must not use it, or the late cancel would silence a
// line that caller still serves.
func (c *Connection) releaseMarketDataLineForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	err := c.cancelMarketDataForEpoch(ctx, reqID, epoch)
	if err != nil && reqID > 0 && reqID <= maxProtoInt32 {
		c.settleMarketDataCancel(c.encodeMsg(cancelMktData, 1, reqID), reqID, epoch)
	}
	return err
}

// marketDataCancelRetry is the first wait before a cancel that could not be
// sent is tried again; it doubles up to marketDataCancelRetryMax. Engineering
// pacing for a debt the connection owes the Gateway, not a limit on anything.
const (
	marketDataCancelRetry    = time.Second
	marketDataCancelRetryMax = 30 * time.Second
)

// settleMarketDataCancel keeps a cancel that could not be sent owed until it
// is sent or its session ends. Callers cancel once, most within a release
// window of a few seconds, and by then have dropped their record of the line,
// so a cancel that missed its window was never tried again: the Gateway kept
// streaming the line, its pool slot stayed held, and each such line was gone
// until the next redial. Lines nobody reads then fill the pool and their ticks
// keep the reader busy. On 2026-11-12, 17 and 18 the full pool held 45 to 71
// option lines; the log could not say how many were orphans. The slot stays
// held while the cancel
// is owed, because the Gateway still counts the line. A reconnect on this
// Connection releases every slot itself, and the Gateway drops every line of
// a closed socket.
func (c *Connection) settleMarketDataCancel(msg []byte, reqID int, epoch uint64) {
	c.marketDataSlotsMu.Lock()
	slot, held := c.marketDataSlots[reqID]
	owed := held && slot.epoch == epoch && !slot.cancelOwed
	if owed {
		slot.cancelOwed = true
		c.marketDataSlots[reqID] = slot
	}
	c.marketDataSlotsMu.Unlock()
	if !owed {
		return
	}
	ended := c.marketDataAdmissionEnded(c.outboundSessionState.Load())
	wait := c.cancelRetryWait
	if wait <= 0 {
		wait = marketDataCancelRetry
	}
	go func() {
		// The retries end with the session: its sends are refused from then on.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-ended:
				cancel()
			case <-ctx.Done():
			}
		}()
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if c.BrokerSessionEpoch() != epoch {
				return
			}
			// A 200 or 354 for the line may have released the slot
			// meanwhile; then nothing is owed any more.
			c.marketDataSlotsMu.Lock()
			slot, held := c.marketDataSlots[reqID]
			c.marketDataSlotsMu.Unlock()
			if !held || slot.epoch != epoch || !slot.cancelOwed {
				return
			}
			// Background lane: cancels that failed together must not queue
			// ahead of an order when they are tried again.
			if err := c.sendMessageWithTypeContextForEpoch(WithRequestPriority(ctx, PriorityBackground), msg, RequestTypeMarketDataCancel, epoch, true); err == nil {
				c.releaseMarketDataSlotAtEpoch(reqID, epoch)
				return
			}
			wait = min(2*wait, marketDataCancelRetryMax)
			// Up to a quarter more, so they do not all come due at once.
			timer.Reset(wait + time.Duration(rand.Int63n(int64(wait/4)+1)))
		}
	}()
}

// parsePositionMultiSnapshotRow reads the legacy PositionMulti callback:
// version, request ID, account, contract, position, average cost, model code.
// Account/model conflicts and malformed quantities cannot certify an empty or
// smaller holding. The current maximum negotiated server version is 203.
func parsePositionMultiSnapshotRow(fields []string, account string) (*RawPosition, error) {
	if len(fields) < 18 || fields[1] != "1" {
		return nil, fmt.Errorf("malformed positions snapshot callback")
	}
	if !strings.EqualFold(strings.TrimSpace(fields[3]), account) || fields[17] != "" {
		return nil, ErrAccountSummaryScopeConflict
	}
	conID, conErr := strconv.Atoi(fields[4])
	quantity, qtyErr := strconv.ParseFloat(fields[15], 64)
	cost, costErr := strconv.ParseFloat(fields[16], 64)
	strike := 0.0
	var strikeErr error
	if fields[8] != "" {
		strike, strikeErr = strconv.ParseFloat(fields[8], 64)
	}
	multiplier := 1
	var multiplierErr error
	if fields[10] != "" {
		multiplier, multiplierErr = strconv.Atoi(fields[10])
	}
	if conErr != nil || conID <= 0 || qtyErr != nil || !finiteFloat(quantity) || costErr != nil || !finiteFloat(cost) ||
		strikeErr != nil || !finiteFloat(strike) || multiplierErr != nil || multiplier <= 0 || fields[5] == "" || fields[6] == "" || fields[12] == "" {
		return nil, fmt.Errorf("malformed positions snapshot callback")
	}
	return &RawPosition{Account: account, Position: quantity, AverageCost: cost, Contract: Contract{
		ConID: conID, Symbol: fields[5], SecType: fields[6], Expiry: fields[7], Strike: strike,
		Right: fields[9], Multiplier: multiplier, Exchange: fields[11], Currency: fields[12], LocalSymbol: fields[13], TradingClass: fields[14],
	}}, nil
}

// RequestPositions requests current positions via the one-shot reqPositions
// wire path. Library-callable; the daemon prefers the streaming portfolio
// path through Connector.CachedPositions backed by RequestAccountUpdates.
func (c *Connection) RequestPositions() error {
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	// Begin an isolated generation. The streaming projection and its current
	// health remain untouched while the singleton reqPositions response is
	// empty or partial.
	c.portfolioProjectionMu.Lock()
	c.positionsSnapshot = make(map[string]*RawPosition)
	c.positionsSnapshotResult = nil
	c.positionsSnapshotActive = true
	c.portfolioProjectionMu.Unlock()

	// Clear the end channel to ensure we wait for new data
	select {
	case <-c.positionsEndChan:
	default:
	}

	msg := c.encodeMsg(reqPositions, "1")
	return c.sendMessage(msg)
}

// WaitForPositionsEnd waits for the matching msgPositionEnd frame after a
// RequestPositions call. Library-callable companion to RequestPositions
// (daemon uses the streaming path; see RequestPositions for details).
func (c *Connection) WaitForPositionsEnd(timeout time.Duration) error {
	select {
	case <-c.positionsEndChan:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for positions end")
	}
}

func (c *Connection) completePositionsSnapshot() {
	c.portfolioProjectionMu.Lock()
	defer c.portfolioProjectionMu.Unlock()
	if !c.positionsSnapshotActive {
		return
	}
	c.positionsSnapshotResult = make(map[string]*RawPosition, len(c.positionsSnapshot))
	maps.Copy(c.positionsSnapshotResult, c.positionsSnapshot)
	c.positionsSnapshot = nil
	c.positionsSnapshotActive = false
}

// summarySnapshot accumulates the account-summary rows for one
// reqAccountSummary request, keyed like the shared accountSummary map
// (`<tag>` or `<tag>_<CCY>`), except that admitted ledger rows sit under
// accountSummaryLedgerKeyPrefix. done is closed when the gateway emits
// accountSummaryEnd for the request's reqID.
type summarySnapshot struct {
	settlementObservation AccountSettlementObservation
	values                map[string]string
	done                  chan struct{}
	expectedAccount       string
	observedRows          int
	scopeConflict         bool
	diagnosticOnly        bool
	brokerErrorCode       int
}

type summarySnapshotResult struct {
	settlementObservation AccountSettlementObservation
	values                map[string]string
	scopeConflict         bool
}

// registerSummarySnapshot opens a per-request accumulation for reqID.
// Must run before the request hits the wire so no row can be missed.
func (c *Connection) registerSummarySnapshot(reqID int, expectedAccount string) {
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	if c.summarySnapshots == nil {
		c.summarySnapshots = make(map[int]*summarySnapshot)
	}
	c.summarySnapshots[reqID] = &summarySnapshot{
		values:          make(map[string]string),
		done:            make(chan struct{}),
		expectedAccount: strings.TrimSpace(expectedAccount),
	}
}

// dropSummarySnapshot removes the per-request accumulation for reqID and
// returns whatever rows arrived. Safe against late rows: the row handler
// looks the snapshot up under the same mutex, so after removal further
// rows only touch the shared map.
func (c *Connection) dropSummarySnapshot(reqID int) summarySnapshotResult {
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	snap := c.summarySnapshots[reqID]
	delete(c.summarySnapshots, reqID)
	if snap == nil {
		return summarySnapshotResult{}
	}
	return summarySnapshotResult{values: snap.values, scopeConflict: snap.scopeConflict, settlementObservation: snap.settlementObservation}
}

// signalSummaryEnd closes the per-request done channel for the reqID
// carried by an accountSummaryEnd message ([msgID, version, reqID]).
func (c *Connection) signalSummaryEnd(fields []string) {
	if len(fields) < 3 {
		return
	}
	reqID, err := strconv.Atoi(strings.TrimSpace(fields[2]))
	if err != nil {
		return
	}
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	snap := c.summarySnapshots[reqID]
	if snap == nil {
		return
	}
	select {
	case <-snap.done:
	default:
		close(snap.done)
	}
}

// RequestAccountSummary starts an account-summary request for reqID. An empty
// tags string requests the package's default set of account values.
func (c *Connection) RequestAccountSummary(reqID int, tags string) error {
	return c.RequestAccountSummaryForAccount(reqID, tags, c.GetAccountCode())
}

// RequestAccountSummaryForAccount starts one account-bound summary read. TWS
// still receives group "All" because account codes are not account-group
// names; every row must match expectedAccount before publication.
func (c *Connection) RequestAccountSummaryForAccount(reqID int, tags, expectedAccount string) error {
	return c.requestAccountSummaryForAccountContext(context.Background(), reqID, tags, expectedAccount, 0)
}

// requestAccountSummaryForAccountContext opens the summary subscription.
// admitBudget, when positive, bounds the wait for a free subscription.
func (c *Connection) requestAccountSummaryForAccountContext(ctx context.Context, reqID int, tags, expectedAccount string, admitBudget time.Duration) error {
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}
	expectedAccount = strings.TrimSpace(expectedAccount)
	if !accountCodeConcrete(expectedAccount) {
		return ErrAccountSummaryScopeConflict
	}

	// If no tags specified, request all important ones
	if tags == "" {
		tags = "NetLiquidation,BuyingPower,TotalCashValue,GrossPositionValue,UnrealizedPnL,RealizedPnL"
	}
	epoch := c.BrokerSessionEpoch()
	c.cancelStrandedSummaries(ctx, epoch)
	if err := c.summarySchedule.enterOrdinaryWithin(ctx, reqID, epoch, admitBudget); err != nil {
		return err
	}
	if err := c.claimRequestID(reqID); err != nil {
		c.summarySchedule.leaveOrdinary(reqID, epoch)
		return err
	}

	c.registerSummarySnapshot(reqID, expectedAccount)

	// Clear the legacy end channel to ensure we wait for new data
	select {
	case <-c.acctSummaryEndChan:
	default:
	}

	// reqAccountSummary message:
	// 0: msgID (62)
	// 1: version (1)
	// 2: reqId
	// 3: group ("All" to get all accounts)
	// 4: tags (comma-separated list)
	msg := c.encodeMsg(reqAccountSummary, "1", reqID, "All", tags)
	if err := c.sendMessageWithTypeContextForEpochGuarded(ctx, msg, RequestTypeGeneral, epoch, true, nil); err != nil {
		c.dropSummarySnapshot(reqID)
		if SendDispositionOf(err) == SendDispositionDefinitelyUnsent {
			c.summarySchedule.leaveOrdinary(reqID, epoch)
		} else {
			c.strandSummary(reqID, epoch)
		}
		return err
	}
	return nil
}

// WaitForAccountSummaryEnd waits until an account-summary request completes or
// timeout elapses.
func (c *Connection) WaitForAccountSummaryEnd(timeout time.Duration) error {
	select {
	case <-c.acctSummaryEndChan:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timeout waiting for account summary end")
	}
}

// awaitAccountSummarySnapshot blocks until the gateway emits
// accountSummaryEnd for reqID (or timeout elapses) and returns only the
// rows that arrived for that request. The isolation matters: the shared
// accountSummary map is also fed by the streaming reqAccountUpdates
// subscription, so unrelated updates cannot overwrite this request snapshot.
func (c *Connection) awaitAccountSummarySnapshot(reqID int, timeout time.Duration) (map[string]string, AccountSettlementObservation, error) {
	return c.awaitAccountSummarySnapshotContext(context.Background(), reqID, timeout)
}

func (c *Connection) awaitAccountSummarySnapshotContext(ctx context.Context, reqID int, timeout time.Duration) (map[string]string, AccountSettlementObservation, error) {
	c.accountMu.RLock()
	snap := c.summarySnapshots[reqID]
	c.accountMu.RUnlock()
	if snap == nil {
		return nil, AccountSettlementObservation{}, fmt.Errorf("no account summary request registered for reqID %d", reqID)
	}
	select {
	case <-snap.done:
		result := c.dropSummarySnapshot(reqID)
		if result.scopeConflict {
			return nil, AccountSettlementObservation{}, ErrAccountSummaryScopeConflict
		}
		return result.values, result.settlementObservation, nil
	case <-ctx.Done():
		c.dropSummarySnapshot(reqID)
		return nil, AccountSettlementObservation{}, ctx.Err()
	case <-time.After(timeout):
		c.dropSummarySnapshot(reqID)
		return nil, AccountSettlementObservation{}, fmt.Errorf("timeout waiting for account summary end")
	}
}

// CancelAccountSummary cancels the account-summary request identified by reqID.
func (c *Connection) CancelAccountSummary(reqID int) error {
	if reqID <= 0 || reqID > maxProtoInt32 {
		return fmt.Errorf("account-summary request ID must be a positive signed 32-bit integer")
	}
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	epoch := c.BrokerSessionEpoch()
	err := c.sendMessage(c.encodeMsg(cancelAccountSummary, "1", reqID))
	if err == nil {
		c.summarySchedule.leaveOrdinary(reqID, epoch)
	}
	return err
}

func (c *Connection) cancelAccountSummaryForEpoch(ctx context.Context, reqID int, epoch uint64, guard func() error) error {
	msg := c.encodeMsg(cancelAccountSummary, "1", reqID)
	err := c.sendMessageWithTypeContextForEpochGuarded(ctx, msg, RequestTypeGeneral, epoch, true, guard)
	if err == nil {
		c.summarySchedule.leaveOrdinary(reqID, epoch)
	} else {
		c.strandSummary(reqID, epoch)
	}
	return err
}

// strandSummary records a subscription that may be open at IBKR with no
// cancellation sent. Only the current session's are kept: a socket change
// ends them at IBKR and resets the schedule.
func (c *Connection) strandSummary(reqID int, epoch uint64) {
	s := &c.summarySchedule
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.BrokerSessionEpoch() != epoch {
		return
	}
	if s.ordinary == nil {
		s.ordinary = make(map[int]uint64)
	}
	if s.stranded == nil {
		s.stranded = make(map[int]uint64)
	}
	s.ordinary[reqID] = epoch
	s.stranded[reqID] = epoch
}

// cancelStrandedSummaries re-sends this session's failed cancellations before
// a new subscription. IBKR allows a client two account-summary subscriptions;
// two stranded ones refuse every later read with code 322 until the socket
// ends. It stops at the first failure: the transport is still not accepting.
func (c *Connection) cancelStrandedSummaries(ctx context.Context, epoch uint64) {
	for _, reqID := range c.summarySchedule.strandedFor(epoch) {
		cancelCtx, cancel := context.WithTimeout(ctx, time.Second)
		err := c.cancelAccountSummaryForEpoch(cancelCtx, reqID, epoch, nil)
		cancel()
		if err != nil {
			return
		}
	}
}

// GetPositions returns a detached map containing the current position cache.
func (c *Connection) GetPositions() map[string]*RawPosition {
	c.positionsMu.RLock()
	defer c.positionsMu.RUnlock()

	// Return a copy to prevent external modification
	result := make(map[string]*RawPosition)
	maps.Copy(result, c.positions)
	return result
}

// GetPositionsSnapshot returns the most recent complete reqPositions result.
// It is isolated from reqAccountUpdates; nil means no completed snapshot.
func (c *Connection) GetPositionsSnapshot() map[string]*RawPosition {
	c.portfolioProjectionMu.RLock()
	defer c.portfolioProjectionMu.RUnlock()
	if c.positionsSnapshotResult == nil {
		return nil
	}
	result := make(map[string]*RawPosition, len(c.positionsSnapshotResult))
	maps.Copy(result, c.positionsSnapshotResult)
	return result
}

// GetPositionsWithPortfolioHealth captures the cached portfolio rows and the
// stream receipts under one lock order and returns detached values.
func (c *Connection) GetPositionsWithPortfolioHealth() (map[string]*RawPosition, PortfolioStreamHealth) {
	c.portfolioProjectionMu.RLock()
	defer c.portfolioProjectionMu.RUnlock()
	c.positionsMu.RLock()
	c.portfolioHealthMu.RLock()
	result := make(map[string]*RawPosition, len(c.positions))
	maps.Copy(result, c.positions)
	health := c.portfolioHealth
	c.portfolioHealthMu.RUnlock()
	c.positionsMu.RUnlock()
	return result, health
}

// PortfolioProjectionGeneration returns the current structural portfolio
// generation. Price, mark, and P&L-only updates do not advance it.
func (c *Connection) PortfolioProjectionGeneration() uint64 {
	if c == nil {
		return 0
	}
	c.portfolioProjectionMu.RLock()
	c.portfolioHealthMu.RLock()
	generation := c.portfolioHealth.ProjectionGeneration
	c.portfolioHealthMu.RUnlock()
	c.portfolioProjectionMu.RUnlock()
	return generation
}

// GetPosition returns the cached position for key, if present.
func (c *Connection) GetPosition(key string) (*RawPosition, bool) {
	c.positionsMu.RLock()
	defer c.positionsMu.RUnlock()

	pos, exists := c.positions[key]
	return pos, exists
}

// GetAccountCode returns the last known managed account code.
func (c *Connection) GetAccountCode() string {
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	return c.account
}

// GetAccountSummary returns a detached copy of the current account-summary
// cache.
func (c *Connection) GetAccountSummary() map[string]string {
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()

	// Return a copy to prevent external modification
	result := make(map[string]string)
	maps.Copy(result, c.accountSummary)
	return result
}

// GetAccountValue returns the cached account value for key, if present.
func (c *Connection) GetAccountValue(key string) (string, bool) {
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()

	value, exists := c.accountSummary[key]
	return value, exists
}

// RequestAccountUpdates subscribes to streaming account and portfolio updates
// for account.
func (c *Connection) RequestAccountUpdates(account string) error {
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	// A multi-account login's managedAccounts value is a list, not a code.
	// Binding the stream to it would put a comma-separated string in
	// PortfolioStreamHealth.Account and leave every concrete-account check
	// downstream silently disabled; leave it empty and let the first frame
	// bind instead.
	bound := strings.TrimSpace(account)
	if !accountCodeConcrete(bound) {
		bound = strings.TrimSpace(c.GetAccountCode())
	}
	if !accountCodeConcrete(bound) {
		bound = ""
	}
	c.resetPortfolioStreamHealth(bound, time.Now().UTC())

	msg := c.encodeMsg(reqAcctData, "2", "1", account)
	return c.sendMessage(msg)
}

// RefreshAccountUpdates ends the account-updates subscription and starts it
// again, for a self-heal. TWS does not answer a subscribe on a live
// subscription with a download: after its nightly restart on 2026-11-21 it
// sent no row and no end marker to the first 21 repeats, and the book stayed
// held for 3h40m; on 2026-11-24 the repeats got nothing for seven minutes
// until a restart's new socket downloaded the whole book at once.
// While a generation for the same account and broker session is still
// staging, its rows and short marker stay, so rows TWS sends late still
// complete it once they foot; fresh, or any other state, starts a new
// generation.
func (c *Connection) RefreshAccountUpdates(account string, fresh bool) error {
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}
	if err := c.sendMessage(c.encodeMsg(reqAcctData, "2", "0", account)); err != nil {
		return err
	}
	if fresh || !c.portfolioStagingContinues(account) {
		return c.RequestAccountUpdates(account)
	}
	return c.sendMessage(c.encodeMsg(reqAcctData, "2", "1", account))
}

func (c *Connection) portfolioStagingContinues(account string) bool {
	account = strings.TrimSpace(account)
	epoch := c.BrokerSessionEpoch()
	c.accountMu.RLock()
	receipt := c.accountStreamReceipt
	c.accountMu.RUnlock()
	c.portfolioProjectionMu.RLock()
	defer c.portfolioProjectionMu.RUnlock()
	c.portfolioHealthMu.RLock()
	defer c.portfolioHealthMu.RUnlock()
	h := c.portfolioHealth
	return c.portfolioStagingActive && accountCodeConcrete(account) &&
		strings.EqualFold(strings.TrimSpace(h.Account), account) &&
		strings.EqualFold(receipt.account, account) && receipt.epoch == epoch &&
		h.ScopeConflictAt.IsZero() && h.InvalidPayloadAt.IsZero()
}

// stagedPortfolioCoverage is the share of the gross position value the
// staged generation's rows account for, for the held-book warning.
func (c *Connection) stagedPortfolioCoverage() (float64, bool) {
	accountValues := c.GetAccountSummary()
	c.portfolioProjectionMu.RLock()
	defer c.portfolioProjectionMu.RUnlock()
	if !c.portfolioStagingActive {
		return 0, false
	}
	return portfolioGrossCoverage(c.portfolioStaging, accountValues, c.config.FXRateToBase)
}

// RequestCurrentTime asks the gateway for its current time as a heartbeat.
func (c *Connection) RequestCurrentTime() error {
	if !c.IsConnected() {
		return fmt.Errorf("not connected to IBKR")
	}

	msg := c.encodeMsg(reqCurrentTime, "1")
	admitted := c.outboundSessionState.Load()
	return c.rateLimiter.SubmitWithRetries(RequestTypeHeartbeat, func() error {
		var dead *writeFailure
		defer func() { c.endSessionAfterFailedWrite(admitted, dead) }()
		return c.withTransport(false, func() error {
			lengthBytes := make([]byte, 4)
			binary.BigEndian.PutUint32(lengthBytes, uint32(len(msg)))

			c.setSocketWriteDeadline(time.Now().Add(socketWriteTimeout))
			defer c.setSocketWriteDeadline(time.Time{})
			if _, err := c.writer.Write(lengthBytes); err != nil {
				dead = c.failedWrite(err)
				return err
			}

			if _, err := c.writer.Write(msg); err != nil {
				dead = c.failedWrite(err)
				return err
			}

			if err := c.writer.Flush(); err != nil {
				dead = c.failedWrite(err)
				return err
			}
			return nil
		})
	}, 0) // No retries: heartbeat failures should surface immediately
}

// pauseTransport prevents non-handshake writers from accessing the socket.
// It is idempotent and safe to call multiple times.
func (c *Connection) pauseTransport() {
	if c.transportCond == nil {
		return
	}
	c.transportMu.Lock()
	c.transportPaused = true
	c.transportMu.Unlock()
}

// beginOutboundSession invalidates the prior outbound socket generation and
// pauses ordinary writers while a new handshake is in progress. The returned
// generation may be published only by activateOutboundSession.
func (c *Connection) beginOutboundSession() uint64 {
	state := c.publishRevokedOutboundSession()
	if c.transportCond == nil {
		return state
	}
	c.transportMu.Lock()
	c.transportPaused = true
	c.transportCond.Broadcast() // senders of the revoked generation stop waiting
	c.transportMu.Unlock()
	return state
}

// activateOutboundSession publishes a successfully handshaken generation.
func (c *Connection) activateOutboundSession(state uint64) bool {
	if c.transportCond == nil {
		return state&1 != 0 && c.outboundSessionState.CompareAndSwap(state, state&^uint64(1))
	}
	c.transportMu.Lock()
	defer c.transportMu.Unlock()
	if state&1 == 0 || !c.outboundSessionState.CompareAndSwap(state, state&^uint64(1)) {
		return false
	}
	c.transportPaused = false
	c.transportCond.Broadcast()
	return true
}

// invalidateOutboundSession revokes protected-write authority under the same
// lock as the first socket byte. Senders queued on the revoked generation stop
// waiting either way. With pause (a lost session) they return a zero-byte
// refusal and senders admitted after the revocation stay parked for
// reconnect; final shutdown passes false, so queued senders proceed and a
// protected one refuses at its final generation check.
func (c *Connection) invalidateOutboundSession(pause bool) {
	// Publish revocation before waiting for a writer that already owns
	// transportMu. A queued sender that wins the mutex next observes the new
	// generation; a sender already past its final check linearizes first.
	c.publishRevokedOutboundSession()
	if c.transportCond == nil {
		return
	}
	c.transportMu.Lock()
	c.transportPaused = pause
	// Paused or not, senders of the revoked generation stop waiting.
	c.transportCond.Broadcast()
	c.transportMu.Unlock()
}

func (c *Connection) publishRevokedOutboundSession() uint64 {
	for {
		old := c.outboundSessionState.Load()
		nextGeneration := (old >> 1) + 1
		next := (nextGeneration << 1) | 1
		if c.outboundSessionState.CompareAndSwap(old, next) {
			c.endMarketDataAdmission()
			return next
		}
	}
}

// resumeTransport unblocks any goroutines waiting to send IBKR messages.
func (c *Connection) resumeTransport() {
	if c.transportCond == nil {
		return
	}
	c.transportMu.Lock()
	if !c.transportPaused {
		c.transportMu.Unlock()
		return
	}
	c.transportPaused = false
	c.transportCond.Broadcast()
	c.transportMu.Unlock()
}

// withTransport provides exclusive, sequential access to the underlying writer.
// When allowDuringPause is false the call will block until the transport is resumed,
// ensuring handshake and reconnect flows can run without interleaving payloads from
// other goroutines.
func (c *Connection) withTransport(allowDuringPause bool, fn func() error) error {
	if c.transportCond == nil {
		return fn()
	}
	c.transportMu.Lock()
	for c.transportPaused && !allowDuringPause {
		c.transportCond.Wait()
	}
	defer c.transportMu.Unlock()
	return fn()
}

// errOutboundSessionEnded refuses a send whose session ended while it waited
// behind a paused transport.
var errOutboundSessionEnded = errors.New("broker session ended while the send waited for the transport")

// withSessionTransport is withTransport for a send admitted while the
// outbound session generation was admitted's. A paused transport resumes
// only when this Connection reconnects, and the daemon redials on a new
// Connection, so a sender of an ended generation would wait forever: on
// 2026-10-27 one such history read held the breadth refresh open past the
// session loss. It fails unsent instead; its request id belonged to the ended
// session's namespace anyway. A pause within the admitted generation (a
// handshake not yet activated) is still waited out.
func (c *Connection) withSessionTransport(admitted uint64, fn func() error) error {
	if c.transportCond == nil {
		return fn()
	}
	c.transportMu.Lock()
	defer c.transportMu.Unlock()
	for c.transportPaused && c.outboundSessionState.Load()>>1 == admitted>>1 {
		c.transportCond.Wait()
	}
	if c.transportPaused {
		return errOutboundSessionEnded
	}
	return fn()
}

// RegisterHandler adds a handler for msgID and returns the identifier accepted
// by [Connection.UnregisterHandler]. A nil handler is ignored and returns zero.
func (c *Connection) RegisterHandler(msgID int, handler func([]string)) uint64 {
	if handler == nil {
		return 0
	}
	c.handlersMu.Lock()
	c.handlerSeq++
	entry := handlerEntry{id: c.handlerSeq, fn: handler}
	c.msgHandlers[msgID] = append(c.msgHandlers[msgID], entry)
	c.handlersMu.Unlock()
	return entry.id
}

// tapInboundFrames arms fn to see every current-session inbound frame,
// fields[0] its message id, before the frame's own handlers run, until
// release. It is for diagnostics only: fn must not block or change fields.
func (c *Connection) tapInboundFrames(fn func(fields []string, epoch uint64)) (release func()) {
	id := c.RegisterHandlerAtEpoch(msgInboundTap, fn)
	c.inboundTaps.Add(1)
	return sync.OnceFunc(func() {
		c.UnregisterHandler(msgInboundTap, id)
		c.inboundTaps.Add(-1)
	})
}

// RegisterHandlerAtEpoch adds a handler that receives the socket epoch that
// the Connection reader observed; register before the corresponding request.
func (c *Connection) RegisterHandlerAtEpoch(msgID int, handler func([]string, uint64)) uint64 {
	if handler == nil {
		return 0
	}
	c.handlersMu.Lock()
	c.handlerSeq++
	entry := handlerEntry{id: c.handlerSeq, fnAtEpoch: handler}
	c.msgHandlers[msgID] = append(c.msgHandlers[msgID], entry)
	c.handlersMu.Unlock()
	return entry.id
}

// GetNextRequestID reserves and returns the next connection-local request ID.
// Request and order IDs deliberately share one monotonic frontier so a delayed
// broker error can never be reinterpreted as a later order event. Zero means
// the signed 32-bit broker namespace is exhausted.
func (c *Connection) GetNextRequestID() int {
	reqID, _, err := c.reserveNextRequestID()
	if err != nil {
		return 0
	}
	return reqID
}

func (c *Connection) reserveNextRequestID() (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.reserveNextRequestIDLocked()
}

func (c *Connection) reserveNextRequestIDForEpoch(expectedEpoch uint64) (int, uint64, error) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if epoch := c.brokerSessionEpoch.Load(); epoch != expectedEpoch {
		return 0, epoch, fmt.Errorf("%w: broker socket generation changed before request ID reservation", ErrBrokerIDNamespaceConflict)
	}
	return c.reserveNextRequestIDLocked()
}

func (c *Connection) reserveNextRequestIDLocked() (int, uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if !c.haveNextValidID || c.brokerIDExhausted {
		return 0, epoch, fmt.Errorf("broker request/order id namespace unavailable")
	}
	reqID := max(c.reqIDSeq, c.nextOrderID)
	if reqID <= 0 {
		reqID = 1
	}
	if reqID > maxProtoInt32 {
		c.brokerIDExhausted = true
		return 0, epoch, fmt.Errorf("broker request/order id namespace unavailable")
	}
	if reqID == maxProtoInt32 {
		c.brokerIDExhausted = true
	} else {
		c.reqIDSeq = reqID + 1
	}
	c.reservedRequestIDs[reqID] = struct{}{}
	return reqID, epoch, nil
}

func (c *Connection) nextRequestID() (int, error) {
	id, epoch, err := c.reserveNextRequestID()
	if err != nil {
		return 0, err
	}
	if _, err := c.claimRequestIDForEpoch(id, epoch); err != nil {
		return 0, err
	}
	return id, nil
}

func (c *Connection) nextRequestIDForForwarding() (int, error) {
	id, _, err := c.nextRequestIDForForwardingWithEpoch()
	return id, err
}

func (c *Connection) nextRequestIDForForwardingWithEpoch() (int, uint64, error) {
	return c.reserveNextRequestID()
}

// discardRequestIDReservation drops retry provenance without moving the
// frontier backward. It is used when an internally generated request ID never
// reaches the Connection claim/send boundary.
func (c *Connection) discardRequestIDReservation(id int) {
	if c == nil || id <= 0 {
		return
	}
	c.reqIDMu.Lock()
	delete(c.reservedRequestIDs, id)
	c.reqIDMu.Unlock()
}

func (c *Connection) discardOrderIDReservation(id int) {
	if c == nil || id <= 0 {
		return
	}
	c.reqIDMu.Lock()
	delete(c.reservedOrderIDs, id)
	c.reqIDMu.Unlock()
}

func (c *Connection) claimRequestID(id int) error {
	_, err := c.claimRequestIDCurrentEpoch(id)
	return err
}

func (c *Connection) claimRequestIDCurrentEpoch(id int) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: request ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimRequestIDLocked(id, nil)
}

func (c *Connection) claimRequestIDForEpoch(id int, expectedEpoch uint64) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: request ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimRequestIDLocked(id, &expectedEpoch)
}

func (c *Connection) claimRequestIDLocked(id int, expectedEpoch *uint64) (uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if expectedEpoch != nil && epoch != *expectedEpoch {
		return epoch, fmt.Errorf("%w: broker socket generation changed before request ID claim", ErrBrokerIDNamespaceConflict)
	}
	if !c.haveNextValidID {
		return epoch, fmt.Errorf("%w: nextValidId has not established the current socket request namespace", ErrBrokerIDNamespaceConflict)
	}
	_, reserved := c.reservedRequestIDs[id]
	if !reserved {
		frontier := max(c.reqIDSeq, c.nextOrderID)
		if c.brokerIDExhausted || id < frontier {
			return epoch, fmt.Errorf("%w: explicit request ID is behind the consumed request/order frontier", ErrBrokerIDNamespaceConflict)
		}
	}
	delete(c.reservedRequestIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return epoch, nil
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
	return epoch, nil
}

func (c *Connection) orderIDOwned(id int) bool {
	if id <= 0 {
		return false
	}
	c.ordersMu.RLock()
	_, open := c.openOrders[id]
	c.ordersMu.RUnlock()
	return open || c.IsWhatIfOrderID(id)
}

func (c *Connection) claimOrderIDCurrentEpoch(id int, alreadyOwned bool) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimOrderIDLocked(id, alreadyOwned, nil, nil, nil)
}

func (c *Connection) claimOrderIDForEpoch(id int, alreadyOwned bool, expectedEpoch uint64) (uint64, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	return c.claimOrderIDLocked(id, alreadyOwned, &expectedEpoch, nil, nil)
}

// claimOrderIDLocked claims an explicit order ID on the current socket
// generation. Below the frontier it accepts an ID reserved for this send, one
// this process placed (alreadyOwned), or one the broker reported on this
// generation as an open order of this client whose report names change, the
// order the caller means to change (#120); without change a report never
// suffices, and a send that names change claims only through ownership or
// the report, never because the ID lies at or above the frontier. fresh, when
// not nil, reports whether the ID was claimed as a new order's (no change
// named; reserved for it, or at or above the frontier) rather than as an
// order this process placed or the broker reported.
func (c *Connection) claimOrderIDLocked(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity, fresh *bool) (uint64, error) {
	epoch := c.brokerSessionEpoch.Load()
	if expectedEpoch != nil && epoch != *expectedEpoch {
		return epoch, fmt.Errorf("%w: broker socket generation changed before order ID claim", ErrBrokerIDNamespaceConflict)
	}
	if !c.haveNextValidID {
		return epoch, fmt.Errorf("%w: nextValidId has not established the current socket order namespace", ErrBrokerIDNamespaceConflict)
	}
	if _, requestReserved := c.reservedRequestIDs[id]; requestReserved {
		return epoch, fmt.Errorf("%w: order ID is owned by a reserved read-only request", ErrBrokerIDNamespaceConflict)
	}
	_, reserved := c.reservedOrderIDs[id]
	report, reported := c.reportedOwnOrderIDs[id]
	reported = reported && report.matches(change)
	ahead := !c.brokerIDExhausted && id >= max(c.reqIDSeq, c.nextOrderID)
	switch {
	case change != nil && !alreadyOwned && !reported:
		return epoch, fmt.Errorf("%w: the order to change is neither this process's nor reported by the broker for this client on the current connection", ErrBrokerIDNamespaceConflict)
	case !reserved && !alreadyOwned && !reported && !ahead:
		return epoch, fmt.Errorf("%w: explicit order ID is behind the consumed request/order frontier", ErrBrokerIDNamespaceConflict)
	}
	if fresh != nil {
		*fresh = change == nil && (reserved || ahead)
	}
	delete(c.reservedOrderIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return epoch, nil
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
	return epoch, nil
}

// claimOrderIDForForwardingAtEpoch validates a Connector-level explicit ID
// and leaves one exact reservation for the subsequent Connection place/WhatIf
// encoder.
func (c *Connection) claimOrderIDForForwardingAtEpoch(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity) (uint64, error) {
	epoch, _, err := c.claimOrderIDForForwardingAtEpochFresh(id, alreadyOwned, expectedEpoch, change)
	return epoch, err
}

// claimOrderIDForForwardingAtEpochFresh is claimOrderIDForForwardingAtEpoch
// that also reports whether the ID was claimed as a new order's.
func (c *Connection) claimOrderIDForForwardingAtEpochFresh(id int, alreadyOwned bool, expectedEpoch *uint64, change *OrderChangeIdentity) (uint64, bool, error) {
	if id <= 0 || id > maxProtoInt32 {
		return 0, false, fmt.Errorf("%w: order ID is outside the signed 32-bit broker namespace", ErrBrokerIDNamespaceConflict)
	}
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	var fresh bool
	epoch, err := c.claimOrderIDLocked(id, alreadyOwned, expectedEpoch, change, &fresh)
	if err != nil {
		return 0, false, err
	}
	c.reservedOrderIDs[id] = struct{}{}
	return epoch, fresh, nil
}

func (c *Connection) reserveRequestID(allowed func(int) bool) (int, error) {
	id, _, err := c.reserveRequestIDWithEpoch(allowed)
	return id, err
}

func (c *Connection) reserveRequestIDWithEpoch(allowed func(int) bool) (int, uint64, error) {
	const maxRequestIDReservations = 1024
	for range maxRequestIDReservations {
		candidate, epoch, err := c.reserveNextRequestID()
		if err != nil {
			return 0, epoch, err
		}
		if allowed != nil && !allowed(candidate) {
			c.reqIDMu.Lock()
			delete(c.reservedRequestIDs, candidate)
			c.reqIDMu.Unlock()
			continue
		}
		if _, err := c.claimRequestIDForEpoch(candidate, epoch); err != nil {
			return 0, epoch, err
		}
		return candidate, epoch, nil
	}
	return 0, 0, fmt.Errorf("broker request id namespace unavailable")
}

// scanMessages is a split function for the scanner to handle IBKR messages
func (c *Connection) scanMessages(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}

	// Need at least 4 bytes for the length
	if len(data) < 4 {
		return 0, nil, nil
	}

	// Read message length
	msgLength := int(binary.BigEndian.Uint32(data[:4]))
	totalLength := 4 + msgLength

	// Check if we have the complete message
	if len(data) < totalLength {
		return 0, nil, nil
	}

	// Return the message (without length prefix)
	return totalLength, data[4:totalLength], nil
}
