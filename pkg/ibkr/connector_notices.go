// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"strconv"
	"strings"
	"time"
)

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
		// (observed live: 779 system notices, zero msgErrMsg errors).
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
		if symbol == "" && origin.connection != nil {
			if alias, ok := origin.connection.lookupReqAlias(reqID); ok && alias.symbol != "" {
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

	// Never launch an unbound recovery request from an inbound socket callback
	// for error codes 2119/2104/200/320/321/354. Ordinary pollers own
	// resubscription after current-session state has settled; a retired reader
	// therefore cannot write on its successor socket.
	if code == 2108 { // Market data farm disconnected
		// Mark subs unobserved to force refresh path
		c.subMu.Lock()
		for _, sub := range c.subscriptions {
			sub.Observed = false
		}
		c.subMu.Unlock()
	}
	return postBarrier
}
