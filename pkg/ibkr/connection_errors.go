// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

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
	// stale identity (a cached OKE conId, seen live) and stays loud.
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
	// in debug logs while the break holds (1,681 WARN lines in 80 minutes in
	// one break).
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
	// (screen candidates, warrants and units among them: 37 lines in one
	// morning); the requester already classifies it. Only a
	// known conID that stops resolving is an operator-grade warning.
	symbolLookupMiss := note.code == 200 && aliasEntry.secType == "STK" && aliasEntry.conID == 0 && aliasEntry.symbol != ""
	// A requester that marked its context records the verdict itself.
	classifiedMiss := note.code == 200 && aliasEntry.callerClassifiesMiss
	upperMsg := strings.ToUpper(note.message)
	// Echoes of the connector's own actions carry no new information: 300
	// answers a cancel for a ticker the gateway no longer holds (1,690 lines
	// once while TWS was connected but not serving), and 162 "query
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
	// a dozen IND, FUT and BILL misses warned within 5 s of each loss. Outside
	// an outage a code 200 for a known conID keeps its warning: that is a
	// stale identity, not an echo. Dependents of an owned outage log through
	// the owner.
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
