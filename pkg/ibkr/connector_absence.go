// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"
)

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
// two lines per farm per flap (over forty in one weekend morning); a break that outlives this is the one that holds requests.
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
// used for a request without a recorded contract and for gaps recorded by
// older builds (see entitlementGapInstrumentKey for the live key). An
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
// "no security definition" for everything (nightly-reset wedge, once seen
// marking several held symbols and VIX) heals at min(TTL, reconnect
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

// As projects the refusal that suppresses the request onto [*BrokerError].
func (e *MarketDataAbsenceError) As(target any) bool {
	if e == nil || e.Code == 0 {
		return false
	}
	dst, ok := target.(**BrokerError)
	if !ok {
		return false
	}
	*dst = &BrokerError{Code: e.Code, Message: e.Message, Err: e}
	return true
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
// A code-354 "market data not subscribed" notice warns once per subscription
// key per 24 h; repeats inside the window log at INFO, remembered across
// reconnects and daemon restarts. The memory is recorded even while a data farm is impaired: the farm
// veto gates only the absence verdict, never whether a line that warned is
// remembered.
//
// The one warning per 24 h must hold. It once did not: the memory was keyed by the connector's subscription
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
// so a record holding one exact-session key per preview (written by older
// builds) merges into one gap per instrument at its earliest time. Lapsed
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
// answering code 200 for everything) recoverable within
// a minute of the session healing, while the cap bounds a permanently
// unresolvable contract to two honest probes an hour instead of an unbounded
// retry loop (observed live: one delisted held symbol, 3,265 code-200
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
// outage-era verdicts: once the per-farm break notices for the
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
// hiccup, contract-cache race) — observed on the currency-ledger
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
	// marked held names and VIX inactive.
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
// (seen while an unrelated farm was down).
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
// doubled every break and recovery line. Each connector keeps its own farm
// rows; only the log line is shared. The zero value is ready.
//
// Dependents of an owned outage log through the owner.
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
		// Observed live: an untracked 1100 arrived 1ms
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

type inactiveSymbolState struct {
	reason   string
	markedAt time.Time
}

type inactiveCandidateState struct {
	count       int
	lastReason  string
	lastUpdated time.Time
}
