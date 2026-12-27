// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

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

	minServerVerManualOrderTime = 169
	// exerciseOptions gained its last three fields one version at a time.
	minServerVerExerciseManualOrderTime = 180
	minServerVerCustomerAccount         = 183
	minServerVerProfessionalCustomer    = 184
	minServerVerRFQFields               = 187
	minServerVerUndoRFQFields           = 190
	minServerVerCMETaggingFields        = 192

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

// processMessageAtEpoch decodes one inbound frame read under the socket
// generation epoch and runs its handlers under the leases its kind needs. A
// frame of a retired generation reaches only the epoch-aware order handlers.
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
		// lease. Taken inside the handler it inverted the order, and once
		// an order status, an account read and the reconnect's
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

	c.observeCurrentInboundMessage(msgID, fields, epoch)
	c.handleCurrentInboundMessage(msgID, fields, epoch)
}

// observeCurrentInboundMessage tells everything that watches the stream about
// a current-session frame before the frame's own handlers run: the order-ID
// allocator, the own-order and open-order observers, the diagnostics tap and
// the order-status observer, in that order. The caller holds the frame's
// leases.
func (c *Connection) observeCurrentInboundMessage(msgID int, fields []string, epoch uint64) {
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
}

// handleCurrentInboundMessage routes a current-session frame to its built-in
// handler, or to the handlers registered for its ID. The caller holds the
// frame's leases, apart from the kinds that take their own.
func (c *Connection) handleCurrentInboundMessage(msgID int, fields []string, epoch uint64) {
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
		c.recordManagedAccounts(fields, epoch)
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
	case msgAccountSummary:
		c.handleAccountSummaryUnderBrokerScopeLease(fields)
	case msgAccountSummaryEnd:
		// Wire-cadence event: at Info this line alone dominated the log
		// (~9% of the observed volume).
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
		c.recordAccountUpdateTime(fields)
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
		c.dispatchHandlers(msgTickGeneric, fields, epoch)
	case msgSecurityDefinitionOptionalParameter, msgSecurityDefinitionOptionalParameterEnd:
		// reqSecDefOptParams (78) responses arrive once per exchange (75) before
		// a single end marker (76). Connector.FetchOptionExpiries registers
		// per-message handlers via RegisterHandler; route both IDs there.
		c.dispatchHandlers(msgID, fields, epoch)
	default:
		// Contract details may arrive even when the connector did not register a handler.
		// Avoid logging warnings for these routine responses.
		if !c.dispatchHandlers(msgID, fields, epoch) && !isBenignUnhandledMessage(msgID) {
			ibkrLogger.Warnf("[WARNING] Unhandled message ID %d: %v", msgID, fields)
		}
	}
}

// recordManagedAccounts takes the login's account list, and marks it as
// received in this session even when the frame names no account.
func (c *Connection) recordManagedAccounts(fields []string, epoch uint64) {
	acct := managedAccountsField(fields)
	c.accountMu.Lock()
	c.accountsEpoch.Store(epoch)
	if acct != "" {
		c.account = acct
		c.managedAccounts, c.managedAccountsOpaque = parseManagedAccounts(acct)
	}
	c.accountMu.Unlock()
	if acct == "" {
		return
	}
	// The canonical primary client logs this account-wide notice; auxiliary
	// clients receive the same payload and would duplicate it.
	if c.config.ClientID == 1 {
		ibkrLogger.Infof("Managed Accounts: %s", acct)
	}
}

// recordAccountUpdateTime refreshes the time of the last account update,
// unless the account stream is held for a scope conflict or an invalid
// payload.
func (c *Connection) recordAccountUpdateTime(fields []string) {
	// fields: [msgID, version, HH:MM]. fields[1] is the protocol
	// version (always "1") — logging it instead of the timestamp
	// misdirected the debugging in issue #12.
	if len(fields) > 2 {
		// Wire-cadence event, streamed continuously while account
		// updates are subscribed; at Info it was 75% of all daemon
		// log volume (observed live).
		portfolioLogger.Debugf("Account update time: %s", fields[2])
	}
	c.portfolioProjectionMu.Lock()
	c.portfolioHealthMu.Lock()
	if c.portfolioHealth.ScopeConflictAt.IsZero() && c.portfolioHealth.InvalidPayloadAt.IsZero() {
		c.portfolioHealth.LastUpdateAt = time.Now().UTC()
	}
	c.portfolioHealthMu.Unlock()
	c.portfolioProjectionMu.Unlock()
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
			if c.consumeProbeError(fields[2], code, epoch) {
				// Keep pacing, connection loss and all existing numeric-code recovery,
				// but never pass diagnostic broker prose to log/recovery surfaces.
				fields = append([]string(nil), fields...)
				for i := 4; i < len(fields); i++ {
					fields[i] = ""
				}
				if len(fields) > 4 {
					fields[4] = probeNoticeText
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
		fields = c.consumeProbeNotice(fields, epoch)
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
			msgID := determineMessageID(c.serverVersion, msg)
			fields := c.inspectOutbound(msgID, msg)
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
	send := &boundSend{
		msg: msg, additional: additional, dataType: dataType,
		epoch: epoch, requireEpoch: requireEpoch, protected: protectedSend,
		outboundState: c.outboundSessionState.Load(),
	}
	// Check connection status before queueing - reject if disconnecting
	c.statusMu.RLock()
	status := c.status
	c.statusMu.RUnlock()
	if status != StatusConnected {
		return send.unsent(fmt.Errorf("cannot send message: connection status is %v", status))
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
		return c.dispatchBoundSend(dispatchCtx, send, guard)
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

// boundSend is one frame group on its way to the wire, bound to the session it
// was submitted in.
type boundSend struct {
	msg        []byte
	additional [][]byte
	dataType   int // the market data mode to request msg under; 0 for the default

	epoch         uint64
	requireEpoch  bool
	protected     bool   // an order or an epoch-bound read: never written twice
	outboundState uint64 // the outbound session at submission
}

// unsent wraps an error returned before any byte was written.
func (b *boundSend) unsent(err error) error {
	return brokerSendError(err, SendDispositionDefinitelyUnsent, b.protected)
}

// dispatchBoundSend is one paced attempt: it waits for the handshake, takes the
// transport and writes. A failed write is reported once the transport is
// released.
func (c *Connection) dispatchBoundSend(dispatchCtx context.Context, send *boundSend, guard func() error) error {
	if err := dispatchCtx.Err(); err != nil {
		return send.unsent(err)
	}
	if err := c.waitForHandshakeReadyContext(dispatchCtx); err != nil {
		return send.unsent(err)
	}
	if err := dispatchCtx.Err(); err != nil {
		return send.unsent(err)
	}
	var dead *writeFailure
	defer func() { c.endSessionAfterFailedWrite(send.outboundState, dead) }()
	err := c.withSessionTransport(send.outboundState, func() (err error) {
		dead, err = c.writeBoundSendLocked(dispatchCtx, send, guard)
		return err
	})
	if errors.Is(err, errOutboundSessionEnded) {
		return send.unsent(err)
	}
	return err
}

// writeBoundSendLocked holds publication and evidence still, proves the
// session is the one the send was bound to, runs the guard and writes the
// frames. Every refusal before the first byte is definitely unsent. The caller
// holds transportMu. dead is the socket the write failed on, if it did.
func (c *Connection) writeBoundSendLocked(dispatchCtx context.Context, send *boundSend, guard func() error) (dead *writeFailure, err error) {
	if send.protected && c.publicationBarrier != nil {
		// Daemon connector publication takes the exclusive side before it
		// changes the published Connector identity. Acquire this lease only
		// after pacing and transport admission: a queued sender must never
		// keep unpublication waiting while reconnect has the transport
		// paused. Publication and evidence always use this lock order.
		c.publicationBarrier.RLock()
		defer c.publicationBarrier.RUnlock()
	}
	if send.protected && c.evidenceBarrier != nil {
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
		return nil, send.unsent(err)
	}
	if send.requireEpoch {
		if err := c.checkBoundSendEpoch(send.epoch); err != nil {
			return nil, err
		}
	}
	if c.writer == nil {
		return nil, send.unsent(fmt.Errorf("ibkr: send before writer initialised (connection state inconsistent)"))
	}
	if send.protected && (send.outboundState&1 != 0 || c.outboundSessionState.Load() != send.outboundState) {
		return nil, brokerSendError(fmt.Errorf("broker outbound session changed before request send"), SendDispositionDefinitelyUnsent, true)
	}
	frames := append([][]byte{send.msg}, send.additional...)
	defaultMode := c.marketDataDefaultMode
	currentEpoch := c.BrokerSessionEpoch()
	if defaultMode == 0 || c.marketDataModeEpoch != currentEpoch {
		defaultMode = 1
	}
	repairMode := c.marketDataModeDirty && c.marketDataModeEpoch == currentEpoch && determineMessageID(c.serverVersion, send.msg) == reqMktData
	switchMode := send.dataType != 0 || repairMode
	if switchMode {
		requestedMode := send.dataType
		if requestedMode == 0 {
			requestedMode = defaultMode
		}
		frames = [][]byte{c.encodeMsg(reqMarketDataType, 1, requestedMode), send.msg, c.encodeMsg(reqMarketDataType, 1, defaultMode)}
	}

	if guard != nil {
		if err := guard(); err != nil {
			return nil, send.unsent(fmt.Errorf("broker wire guard: %w", err))
		}
	}
	// The outbound generation and invalidation flag are protected by
	// transportMu, which is still held here. This is the last lifecycle
	// read before the first byte and therefore the write linearization
	// point relative to Disconnect/connection loss.
	if err := dispatchCtx.Err(); err != nil {
		return nil, send.unsent(err)
	}
	if send.protected && (send.outboundState&1 != 0 || c.outboundSessionState.Load() != send.outboundState) {
		return nil, brokerSendError(fmt.Errorf("broker outbound session changed before request send"), SendDispositionDefinitelyUnsent, true)
	}
	if switchMode {
		c.marketDataDefaultMode, c.marketDataModeEpoch, c.marketDataModeDirty = defaultMode, currentEpoch, true
	}
	c.setSocketWriteDeadline(time.Now().Add(socketWriteTimeout))
	defer c.setSocketWriteDeadline(time.Time{})
	if dead, err := c.writeFramesLocked(frames, send.protected); err != nil {
		return dead, err
	}
	if switchMode {
		c.marketDataModeDirty = false
	}
	if send.dataType == 0 {
		c.noteDefaultMarketDataModeLocked(send.msg)
	}
	return nil, nil
}

// checkBoundSendEpoch refuses a send whose socket generation has been
// replaced, or whose generation has no order-ID namespace yet.
func (c *Connection) checkBoundSendEpoch(epoch uint64) error {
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
	return nil
}

// writeFramesLocked writes the length-prefixed frames and flushes them once.
// On a failure the error says whether any byte may have reached the socket,
// and dead is the socket that failed. The caller holds transportMu.
func (c *Connection) writeFramesLocked(frames [][]byte, protected bool) (dead *writeFailure, err error) {
	bufferedBefore := c.writer.Buffered()
	accepted := 0
	failed := func(err error) (*writeFailure, error) {
		return c.failedWrite(err), brokerSendError(err, bufferedWriteDisposition(c.writer, bufferedBefore, accepted), protected)
	}
	for _, frame := range frames {
		msgID := determineMessageID(c.serverVersion, frame)
		fields := c.inspectOutbound(msgID, frame)
		c.logOutgoingMessageHex(frame)
		lengthBytes := make([]byte, 4)
		binary.BigEndian.PutUint32(lengthBytes, uint32(len(frame)))
		n, err := c.writer.Write(lengthBytes)
		accepted += n
		if err != nil {
			return failed(err)
		}
		n, err = c.writer.Write(frame)
		accepted += n
		if err != nil {
			return failed(err)
		}
		if c.wireTap != nil {
			c.wireTap.RecordOutbound(msgID, frame, fields)
		}
		c.logPacketOutbound(frame)
	}
	if err := c.writer.Flush(); err != nil {
		return failed(err)
	}
	return nil, nil
}

// noteDefaultMarketDataModeLocked records the session's new default when msg
// sets the market data mode. Only explicit mode setters change the default,
// and only after a successful send; temporary request overrides leave it
// untouched. The caller holds transportMu.
func (c *Connection) noteDefaultMarketDataModeLocked(msg []byte) {
	if determineMessageID(c.serverVersion, msg) != reqMarketDataType {
		return
	}
	fields := c.decodeOutboundMessage(msg)
	if len(fields) < 3 {
		return
	}
	if mode, err := strconv.Atoi(fields[2]); err == nil && mode >= 1 && mode <= 4 {
		c.marketDataDefaultMode, c.marketDataModeEpoch, c.marketDataModeDirty = mode, c.BrokerSessionEpoch(), false
	}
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

	wireLogger.Debugf("[WIRE OUT] msgType=%d len=%d nullAfterType=%v\n                %s",
		msgType, len(msg), hasNullAfterType, hexStr.String())
}

// inspectOutbound warns about a misaligned frame and returns its fields for
// the wire tap. A frame that nothing reads is not decoded, and nil is
// returned: only market-data and historical requests are checked.
func (c *Connection) inspectOutbound(msgID int, msg []byte) []string {
	if c.wireTap == nil && msgID != reqMktData && msgID != reqHistoricalData {
		return nil
	}
	fields := c.decodeOutboundMessage(msg)
	c.logSuspiciousOutbound(msgID, fields)
	return fields
}

type protocolWarning struct {
	Summary string
	Key     string
	Symbol  string
	// Expected marks a frame the broker resolves itself: a market-data
	// request naming symbol, security type, exchange and currency needs no
	// conID. It is kept as parser context but is not a misalignment.
	Expected bool
}

// logSuspiciousOutbound inspects encoded payloads to highlight frames that
// frequently trigger IBKR MART/320 parser faults (e.g., reqID/conID set to 0).
// It works on already-encoded messages, so the request builders need not
// allocate for it. A contract-details request is not checked: conID 0 is how it
// asks for the conID.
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

// readMessage reads a length-prefixed message
func (c *Connection) readMessage() ([]byte, error) {
	// Read message length (4 bytes)
	lengthBytes, err := c.reader.Peek(4)
	if err == io.EOF && len(lengthBytes) > 0 {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		// Only log non-timeout errors (timeouts are expected when no messages)
		// and not a socket this side closed on purpose.
		if netErr, ok := err.(net.Error); (!ok || !netErr.Timeout()) && !errors.Is(err, net.ErrClosed) {
			c.logReadFailure(connectLogger, false, err, "Client %d: Failed to read length: %v", c.config.ClientID, err)
		}
		return nil, err
	}

	msgLength := binary.BigEndian.Uint32(lengthBytes)
	_, _ = c.reader.Discard(len(lengthBytes))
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

		id := strconv.Itoa(int(msgType))
		remaining := msgBytes[4:]
		if msgType == uint32(msgSystemNotification) {
			return []string{id, string(remaining)}
		}
		if c.serverVersion >= minServerVerProtoBufPlaceOrder {
			if fields, ok := summarizeInboundOrderProtoCallback(int(msgType), remaining); ok {
				return fields
			}
		}
		return appendWireFields(append(make([]string, 0, 2+bytes.Count(remaining, wireFieldEnd)), id), remaining)
	}
	return appendWireFields(make([]string, 0, 1+bytes.Count(msgBytes, wireFieldEnd)), msgBytes)
}

var wireFieldEnd = []byte{0}

// sharedFrameBytes is the largest frame whose fields share one string. Ticks,
// the bulk of the stream, are far below it. A handler that keeps one field of a
// larger frame, such as a year of bars, must not keep the whole frame alive.
const sharedFrameBytes = 1024

func appendWireFields(fields []string, frame []byte) []string {
	if len(frame) <= sharedFrameBytes {
		return slices.AppendSeq(fields, strings.SplitSeq(string(frame), "\x00"))
	}
	for field := range bytes.SplitSeq(frame, wireFieldEnd) {
		fields = append(fields, string(field))
	}
	return fields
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

func (c *Connection) requireServerVersion(method string) error {
	if c.serverVersion == 0 {
		return fmt.Errorf("%s: server version not negotiated", method)
	}
	if c.serverVersion < minServerVersionRequired {
		return fmt.Errorf("%s: server version %d is too old (minimum: %d)", method, c.serverVersion, minServerVersionRequired)
	}
	return nil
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
