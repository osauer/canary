// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr/internal/logging"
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
	// the one-second window the earlier startup read had for one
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
	// ErrClientIDInUse marks the IBKR code-326 client-ID collision. Test with
	// errors.Is.
	ErrClientIDInUse = errors.New("IBKR: client ID already in use")
	errClientIDInUse = ErrClientIDInUse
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
	// managedAccountsOpaque is set when the value held an entry that is not
	// one concrete code, which managedAccounts leaves out.
	managedAccountsOpaque bool
	handshakeMu           sync.RWMutex
	handshakeReady        chan struct{}
	useTLS                bool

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
	ordersMu   sync.RWMutex
	openOrders map[int]*IBKROrder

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
	mktDataType map[int]int
	// mktLiveSince is when each reqID was last called live after not being so
	// (see liveFeedSettle).
	mktLiveSince  map[int]time.Time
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
	// message has been processed. It is stored under accountMu, so the list
	// and its session are read as one.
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
		mktLiveSince:         make(map[int]time.Time),
		positions:            make(map[string]*RawPosition),
		accountSummary:       make(map[string]string),
		summarySnapshots:     make(map[int]*summarySnapshot),
		reqIDSeq:             1,
		reservedOrderIDs:     make(map[int]struct{}),
		reservedRequestIDs:   make(map[int]struct{}),
		reportedOwnOrderIDs:  make(map[int]ReportedOwnOrder),
		openOrders:           make(map[int]*IBKROrder),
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
// The context bounds the dial, the handshake and the startAPI backoff; a nil
// context is taken as context.Background.
func (c *Connection) Connect(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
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
		// 7h outage. The real 326 collision above stays at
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
		if err := ctx.Err(); err != nil {
			return err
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
			if cerr := ctx.Err(); cerr != nil {
				return cerr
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
	// Connect returns. A watcher goroutine that had not yet reached its select
	// by then used to see both its stop signal and the cancel ready, and half
	// the time closed the new session's socket.
	var cancelOnce sync.Once
	if cerr := ctx.Err(); cerr != nil {
		_ = netConn.Close()
		return cerr
	}
	stop := context.AfterFunc(ctx, func() { cancelOnce.Do(func() { _ = netConn.Close() }) })
	defer stop()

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
	c.managedAccountsOpaque = false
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
var errOutboundSessionEnded = fmt.Errorf("%w: broker session ended while the send waited for the transport", ErrIBKRUnavailable)

// errRateLimiterStopped ends a request whose session ended before its result.
// It says nothing about whether a send was written (SendDispositionOf does).
var errRateLimiterStopped = fmt.Errorf("%w: rate limiter stopped", ErrIBKRUnavailable)

// withSessionTransport is withTransport for a send admitted while the
// outbound session generation was admitted's. A paused transport resumes
// only when this Connection reconnects, and the daemon redials on a new
// Connection, so a sender of an ended generation would wait forever: once
// one such history read held the breadth refresh open past the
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
