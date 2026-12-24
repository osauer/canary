// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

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
	if a.ConID != b.ConID ||
		a.Symbol != b.Symbol ||
		a.SecType != b.SecType ||
		a.Expiry != b.Expiry ||
		a.Strike != b.Strike ||
		a.Right != b.Right ||
		a.Multiplier != b.Multiplier ||
		a.Exchange != b.Exchange ||
		a.PrimaryExch != b.PrimaryExch ||
		a.Currency != b.Currency ||
		a.LocalSymbol != b.LocalSymbol ||
		a.TradingClass != b.TradingClass ||
		a.SecIDType != b.SecIDType ||
		a.SecID != b.SecID ||
		!slices.Equal(a.ComboLegs, b.ComboLegs) {
		return false
	}
	if a.BondRules == nil || b.BondRules == nil {
		return a.BondRules == b.BondRules
	}
	return *a.BondRules == *b.BondRules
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
	row, ok := parsePortfolioValueRow(fields)
	if !ok {
		c.invalidatePortfolioGeneration(time.Now().UTC())
		portfolioLogger.Warnf("Portfolio generation contained a malformed required field; generation discarded")
		return
	}

	key := cachedPositionKey(row.Account, row.Contract)
	if row.Position == 0 {
		c.removePortfolioRowLocked(key)
		portfolioLogger.Debugf("Position closed: %s", key)
		return
	}
	next := row
	next.ValuationAt = time.Now().UTC()
	c.storePortfolioRowLocked(key, &next)
	if row.Contract.SecType == "OPT" {
		c.seedOptionContract(row.Contract)
	}

	portfolioLogger.Debugf("Updated: %s %.2f @ %.2f, PnL: %.2f",
		key, row.Position, row.MarketPrice, row.UnrealizedPNL)
}

// parsePortfolioValueRow reads a portfolio row of at least 20 fields, or
// reports false when any required field is missing or malformed. ValuationAt
// is left for the caller.
//
// Expected fields for msgPortfolioValue (7):
//
//	0: msgID
//	1: version
//	2: contract.conId
//	3: contract.symbol
//	4: contract.secType
//	5: contract.expiry
//	6: contract.strike
//	7: contract.right
//	8: contract.multiplier
//	9: contract.primaryExchange
//	10: contract.currency
//	11: contract.localSymbol
//	12: contract.tradingClass
//	13: position
//	14: marketPrice
//	15: marketValue
//	16: averageCost
//	17: unrealizedPNL
//	18: realizedPNL
//	19: accountName
func parsePortfolioValueRow(fields []string) (RawPosition, bool) {
	contract, ok := parsePortfolioContract(fields)
	if !ok {
		return RawPosition{}, false
	}
	row := RawPosition{Account: fields[19], Contract: contract}
	for i, amount := range []*float64{&row.Position, &row.MarketPrice, &row.MarketValue, &row.AverageCost, &row.UnrealizedPNL, &row.RealizedPNL} {
		v, err := strconv.ParseFloat(strings.TrimSpace(fields[13+i]), 64)
		if err != nil || !finiteFloat(v) {
			return RawPosition{}, false
		}
		*amount = v
	}
	return row, true
}

// parsePortfolioContract reads the contract of a portfolio row, and reports
// false when a term its instrument needs is missing or malformed.
func parsePortfolioContract(fields []string) (Contract, bool) {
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
	if conIDErr != nil || conID <= 0 || strings.TrimSpace(fields[3]) == "" || secType == "" ||
		strikeErr != nil || !finiteFloat(strike) || (derivativeIdentity && strikeRaw == "") ||
		(requiresDerivativeTerms && (strings.TrimSpace(fields[5]) == "" || (right != "C" && right != "P"))) ||
		multiplierErr != nil || multiplier <= 0 || (requiresMultiplier && multiplierRaw == "") {
		return Contract{}, false
	}
	return Contract{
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
	}, true
}

// removePortfolioRowLocked drops a closed position from the generation being
// downloaded, or from the published one. The caller holds
// portfolioProjectionMu.
func (c *Connection) removePortfolioRowLocked(key string) {
	if c.portfolioStagingActive {
		delete(c.portfolioStaging, key)
		return
	}
	c.positionsMu.Lock()
	_, changed := c.positions[key]
	delete(c.positions, key)
	if changed {
		c.advancePortfolioProjectionGeneration()
	}
	c.positionsMu.Unlock()
}

// storePortfolioRowLocked puts a row into the generation being downloaded, or
// into the published one, whose generation number advances only when the
// position's structure changed. Contract terms already known for the same
// contract are kept. The caller holds portfolioProjectionMu.
func (c *Connection) storePortfolioRowLocked(key string, next *RawPosition) {
	if c.portfolioStagingActive {
		if existing := c.portfolioStaging[key]; existing != nil && existing.Contract.ConID == next.Contract.ConID {
			next.Contract = mergeCachedPositionContract(existing.Contract, next.Contract)
		}
		c.portfolioStaging[key] = next
		c.retryShortPortfolioDownloadLocked(next.ValuationAt)
		return
	}
	c.positionsMu.Lock()
	existing := c.positions[key]
	if existing != nil && existing.Contract.ConID == next.Contract.ConID {
		next.Contract = mergeCachedPositionContract(existing.Contract, next.Contract)
	}
	structuralChange := !samePortfolioStructure(existing, next)
	c.positions[key] = next
	if structuralChange {
		c.advancePortfolioProjectionGeneration()
	}
	c.positionsMu.Unlock()
}

// seedOptionContract fills the option contract cache from portfolio data so
// SubscribeOption can skip the reqContractData round-trip for held options.
// msgPortfolioValue carries the full contract spec including ConID;
// resolveOptionContract will hit this cache on the next call. Without this
// seed, every held option leg pays a 5 s × N-exchange-attempts penalty on cold
// cache, blowing the positions deadline before the Greeks tick can be captured.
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
func (c *Connection) seedOptionContract(contract Contract) {
	cacheKey := optionContractKey(contract.Symbol, contract.TradingClass, contract.Expiry, contract.Strike, contract.Right)
	detail := ContractDetailsLite{
		Symbol:       contract.Symbol,
		SecType:      contract.SecType,
		Expiry:       contract.Expiry,
		Strike:       contract.Strike,
		Right:        contract.Right,
		Exchange:     "",
		PrimaryExch:  contract.PrimaryExch,
		ConID:        contract.ConID,
		LocalSymbol:  contract.LocalSymbol,
		TradingClass: contract.TradingClass,
	}
	c.optionContractMu.Lock()
	c.optionContractCache[cacheKey] = detail
	c.optionContractMu.Unlock()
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
// account codes. Aggregates and empty entries are dropped; opaque reports a
// dropped entry that was not empty. IBKR ends the list with a comma, so an
// empty entry is its syntax.
func parseManagedAccounts(managed string) (accounts []string, opaque bool) {
	for entry := range strings.SplitSeq(managed, ",") {
		entry = strings.TrimSpace(entry)
		if accountCodeConcrete(entry) {
			accounts = append(accounts, entry)
		} else if entry != "" {
			opaque = true
		}
	}
	return accounts, opaque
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
// subscription with a download: after one nightly restart it sent no row
// and no end marker to the first 21 repeats, and the book stayed held for
// 3h40m; another time the repeats got nothing for seven minutes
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
