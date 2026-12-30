// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package marketevents keeps what the market says about trading a stock now:
// how many shares can be borrowed and at what fee, whether it is on the Reg SHO
// threshold list, and whether it is halted.
//
// Cache asks each source when it is due: Nasdaq Trader's threshold list and
// halt feed, IBKR's short-stock file with the broker's historical fee rate as
// the fallback for a held short, and generic tick 236. It remembers failures
// and their retry clocks, keeps the last good answers in daemon.db, and turns
// them into flags with the health of every source.
package marketevents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	regSHOFreshFor      = 12 * time.Hour
	regSHOMaxAge        = 96 * time.Hour
	haltsFreshFor       = time.Minute
	borrowPollBudget    = 2500 * time.Millisecond
	inventoryMaxAge     = 2 * time.Minute
	inventoryCacheLimit = 512
	borrowFeeFreshFor   = 15 * time.Minute
	borrowFeeMaxAge     = 90 * time.Minute
	borrowFeeExtremePct = 50.0
	recentHaltWindow    = 24 * time.Hour
	borrowTightShares   = 10_000
	borrowExtremeShares = 1_000

	// borrowPollWorkers bounds the concurrent shortable-tick
	// polls. Each worker is a passive tick-wait on one held market-data
	// subscription, so 8 in flight is negligible against the gateway's
	// slot pool; ibkrpoll.RunBounded caps workers at len(symbols) for small books.
	// Sequential polling made every Stress run pay symbols ×
	// borrowPollBudget for books whose names never deliver
	// tick 236 (observed: 3 EUR names → +7.5 s per run, and the proposal
	// engine's 8 s market-events context expiring mid-snapshot).
	borrowPollWorkers = 8

	// *RetryAfter gate re-fetch attempts after a source
	// failure. Without failure memory a blocked endpoint re-burns its
	// full timeout on EVERY market-events snapshot — observed with
	// ftp3.interactivebrokers.com:21 filtered by the local network: a
	// 10 s dial hang per Stress run, forever. Halts retries sooner than
	// the others because it is the active-halt/LULD detector — a
	// transient failure shouldn't blind it for long — and one timeout
	// per minute is an acceptable cap.
	haltsRetryAfter     = time.Minute
	regSHORetryAfter    = 15 * time.Minute
	borrowFeeRetryAfter = 15 * time.Minute

	// canonicalScopeFor bounds how long the held-name scope the
	// daemon last derived classifies explicit-symbol reads. The proposal
	// refresh (30 s) and stress evaluation (1 min) re-derive it.
	canonicalScopeFor = 2 * time.Minute

	// borrowApplicabilityRetain bounds how long a "not_relevant"
	// borrow verdict from a current portfolio stream outlives that stream's
	// currency. It spans reconnects, resubscriptions and short-download
	// repairs so they do not flip the rows to required and back. A longer
	// outage returns them to required within one borrow-fee retry interval.
	borrowApplicabilityRetain = 15 * time.Minute

	// shortableAbsentRetry bounds how long a "tick 236 never
	// arrived" observation suppresses re-polling that symbol. Pre-market
	// and off-hours probes legitimately see no shortable tick, so the
	// absence must be re-tested once the tape can plausibly have changed;
	// 30 minutes keeps the dead-symbol protection (a never-ticking EUR
	// name costs one extra 2.5 s parallel probe per half hour) while
	// letting borrow inventory heal intra-session.
	shortableAbsentRetry = 30 * time.Minute

	// ftpDialTimeout bounds each borrow-fee FTP connect, so a
	// filtered endpoint fails over instead of consuming the attempt.
	ftpDialTimeout = 4 * time.Second
	// ftpControlTimeout bounds each FTP control command and reply.
	ftpControlTimeout = 10 * time.Second
	// ftpTransferTimeout bounds the passive-mode file transfer
	// separately: the ~2 MB file alone takes several seconds from IBKR.
	ftpTransferTimeout = 45 * time.Second
)

// Cache holds the last good answer of every source, its failures and its
// retry clocks. It is safe for concurrent use.
type Cache struct {
	noIBKRHosts, offline      bool
	infof, warnf              func(string, ...any)
	streamHealth              func(stateio.BrokerScope, ibkrlib.PortfolioStreamHealth, time.Time) string
	positionsInScope          func([]*ibkrlib.RawPosition, stateio.BrokerScope) bool
	fetchRegSHO               func(context.Context, time.Time) (RegSHOEntry, error)
	fetchHalts                func(context.Context) (HaltsEntry, error)
	fetchBorrowFees           func(context.Context, string) (BorrowFeeEntry, error)
	mu                        sync.Mutex
	borrowFeesRefreshGate     chan struct{}
	borrowInventoryGate       chan struct{}
	borrowFeeFallbackMu       sync.Mutex
	regSHO                    RegSHOEntry
	halts                     HaltsEntry
	shortableSavedAt          time.Time
	borrowFees                BorrowFeeEntry
	borrowFeesLastAttempt     *borrowFeeAttempt
	borrowFeesRevision        int64
	borrowFeesHeld            bool // the store has not written the newest fees yet
	borrowingDates            []BorrowFeeDate
	borrowFeeFallback         feeRateState
	borrowFeeFallbackRevision int64
	borrowFeeFallbackLoadedAt time.Time
	// feesFromFuture and listsFromFuture count what was dropped at load because
	// it is dated after now; see FromFuture.
	feesFromFuture, listsFromFuture int
	// borrowFeeFallbackCurrent binds runtime-only entitlement/failure reuse to
	// the exact connector socket session that observed it. A reconnect leaves
	// only the persisted 15-second identical-wire boundary in force.
	borrowFeeFallbackCurrent map[string]ibkrlib.HistoricalSessionBinding
	fetchHistoricalFeeRates  func(context.Context, ibkrlib.Contract, int, time.Duration) ([]ibkrlib.HistoricalBar, error)
	readCachedPositions      func() ([]*ibkrlib.RawPosition, ibkrlib.PortfolioStreamHealth, error)
	regSHOFreshFor           time.Duration
	haltsFreshFor            time.Duration
	now                      func() time.Time

	// shortableAbsent remembers symbols whose shortable tick (236) did not
	// arrive within a full poll budget. Non-US listings never deliver the
	// tick, so without this memory every market-events snapshot re-burns
	// borrowPollBudget per dead symbol. The memory expires after
	// shortableAbsentRetry: the original whole-NY-session scope
	// turned a legitimately quiet pre-market probe into "Borrow Unknown" for
	// the entire trading day (once all six held US names stayed unknown
	// through RTH). A gateway/farm reconnect still clears the map early via
	// ClearShortableAbsence from postConnectSetup.
	shortableAbsent   map[string]time.Time // symbol → when observed absent
	shortableBinding  ibkrlib.ConnectorSessionBinding
	shortableReceipts map[string]borrowInventoryRecord

	// *FailedAt remember the last failed fetch per external source so
	// the *RetryAfter windows can suppress immediate
	// re-fetches. Zero value = no recent failure. Cleared on success.
	regSHOFailedAt time.Time
	haltsFailedAt  time.Time

	// authority is the sole durable runtime store after startup attachment.
	// Borrow-fee failure/backoff is durable; Reg SHO/halt retry timestamps and
	// shortableAbsent remain memory-only control state.
	authority *corestore.Store

	// canonical is the held-name scope last derived from the daemon's own
	// positions read. Memory only; see canonicalScope.
	canonical canonicalScope

	// borrowIrrelevant is the last not-relevant borrow verdict; see
	// borrowApplicability.
	borrowIrrelevant borrowIrrelevance

	// openInventoryTransport, when set, replaces the connector-bound session
	// and tick-236 transport of borrowInventory; tests inject it.
	openInventoryTransport func() (InventoryTransport, bool)
}

// canonicalScope is the held-name market-event scope the daemon
// derived from its own positions read (see rpc.MarketEventScope). Source
// health describes the held book, so only a read of exactly these symbols
// records events:* health; an ad-hoc read describes only its request. unquoted
// names expect no market data and are not expected to report shortable shares.
type canonicalScope struct {
	symbols, unquoted []string
	broker            stateio.BrokerScope
	derivedAt         time.Time
}

// RememberCanonicalScope replaces the canonical scope. Symbols must already be
// normalized.
func (c *Cache) RememberCanonicalScope(symbols, unquoted []string, broker stateio.BrokerScope) {
	now := c.now().UTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.canonical = canonicalScope{symbols: slices.Clone(symbols), unquoted: slices.Clone(unquoted), broker: broker, derivedAt: now}
}

// ScopeFor classifies a read of normalized symbols against the canonical
// scope, which applies only while it is recent and names the same broker
// scope. unquoted lists the requested names the scope knows expect no market
// data; canonical reports that symbols is exactly the canonical scope.
func (c *Cache) ScopeFor(symbols []string, broker stateio.BrokerScope) (unquoted []string, canonical bool) {
	now := c.now().UTC()
	c.mu.Lock()
	scope := c.canonical
	c.mu.Unlock()
	if scope.derivedAt.IsZero() || scope.derivedAt.After(now) || now.Sub(scope.derivedAt) > canonicalScopeFor || !scope.broker.Same(broker) {
		return nil, false
	}
	for _, symbol := range scope.unquoted {
		if _, found := slices.BinarySearch(symbols, symbol); found {
			unquoted = append(unquoted, symbol)
		}
	}
	return unquoted, slices.Equal(symbols, scope.symbols)
}

func (c *Cache) Snapshot(ctx context.Context, symbols []string, hold HoldLine, connector *ibkrlib.Connector, scopeProviders ...func() stateio.BrokerScope) rpc.MarketEventsResult {
	now := c.now().UTC()
	symbols = NormalizeSymbols(symbols)
	res := rpc.MarketEventsResult{
		Kind:          rpc.MarketEventsKind,
		SchemaVersion: rpc.MarketEventsSchemaVersion,
		AsOf:          now,
		Symbols:       symbols,
		BySymbol:      map[string][]rpc.MarketEventFlag{},
		NotExecution:  "Market-event flags are observed context and daemon safety gates; no orders are placed by Canary.",
	}
	if len(symbols) == 0 {
		res.WarningDetails = append(res.WarningDetails, rpc.DataWarning{
			Code:     "market_events_no_symbols",
			Severity: "data_quality",
			Message:  "No symbols were provided and no held underlyings were available.",
			Impact:   "No market-event flags can be evaluated.",
			Action:   "Pass --symbol or hold a stock/ETF position before relying on held-name tags.",
		})
		res.Fingerprint = rpc.BuildMarketEventsFingerprint(&res)
		return res
	}

	regSHO, regSHOHealth, err := c.loadRegSHO(ctx, now)
	res.SourceHealth = append(res.SourceHealth, regSHOHealth)
	if err != nil {
		res.WarningDetails = append(res.WarningDetails, sourceWarning("reg_sho_threshold", err))
	} else {
		for _, sym := range symbols {
			if rec, ok := regSHO.Symbols[sym]; ok {
				res.Flags = append(res.Flags, regSHOFlag(sym, rec, regSHO, now))
			}
		}
	}

	halts, haltsHealth, err := c.loadHalts(ctx, now)
	res.SourceHealth = append(res.SourceHealth, haltsHealth)
	if err != nil {
		res.WarningDetails = append(res.WarningDetails, sourceWarning("halts", err))
	} else {
		for _, sym := range symbols {
			for _, rec := range halts.Records {
				if rec.Symbol == sym {
					if flag, ok := haltFlag(sym, rec, halts, now); ok {
						res.Flags = append(res.Flags, flag)
					}
				}
			}
		}
	}

	var scopeProvider func() stateio.BrokerScope
	var broker stateio.BrokerScope
	if len(scopeProviders) > 0 {
		scopeProvider = scopeProviders[0]
		broker = scopeProvider()
	}
	unquoted, canonical := c.ScopeFor(symbols, broker)
	// Portfolio applicability is independent of provider cadence, so it is
	// derived once here for both borrow sources rather than by the fallback.
	borrowApplicability := c.borrowApplicability(symbols, canonical, connector, scopeProvider)
	borrowHealth := c.borrowInventory(ctx, symbols, unquoted, hold, connector, now, &res)
	borrowHealth.Applicability = borrowApplicability
	res.SourceHealth = append(res.SourceHealth, borrowHealth)
	borrowFees, borrowFeeHealth, err := c.BorrowFees(ctx)
	if err != nil {
		res.WarningDetails = append(res.WarningDetails, sourceWarning("borrow_fee", err))
	}
	bulkBorrowFeeUsable := BorrowFeePolicyUsable(borrowFeeHealth)
	res.BorrowFeeCoverage, borrowFeeHealth = c.borrowFeeCoverage(ctx, symbols, connector, scopeProvider, now, borrowFees, borrowFeeHealth)
	borrowFeeHealth.Applicability = borrowApplicability
	res.SourceHealth = append(res.SourceHealth, borrowFeeHealth)
	if bulkBorrowFeeUsable {
		for _, row := range res.BorrowFeeCoverage {
			if !row.PolicyEligible || row.Source != rpc.BorrowFeeSourceBulkShortStock {
				continue
			}
			if rec, ok := borrowFees.Symbols[row.Symbol]; ok {
				if flag, ok := borrowFeeFlag(row.Symbol, rec, borrowFees, now); ok {
					res.Flags = append(res.Flags, flag)
				}
			}
		}
	}

	slices.SortFunc(res.Flags, func(a, b rpc.MarketEventFlag) int {
		if c := CompareSeverity(a.Severity, b.Severity); c != 0 {
			return c
		}
		if c := strings.Compare(a.Symbol, b.Symbol); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, flag := range res.Flags {
		res.BySymbol[flag.Symbol] = append(res.BySymbol[flag.Symbol], flag)
	}
	if len(res.BySymbol) == 0 {
		res.BySymbol = nil
	}
	// Snapshot authority is the completion boundary, not request start. Broker
	// fallbacks can spend seconds in bounded reads and stamp attempts on
	// completion; keeping the earlier start time would make source evidence
	// appear to come from the future and produce negative ages.
	res.AsOf = c.now().UTC()
	res.Fingerprint = rpc.BuildMarketEventsFingerprint(&res)
	return res
}

// errRetrySuppressed marks the "recent failure, retry window
// still open" path: the source served stale-or-unknown WITHOUT paying
// another fetch timeout. The message lands in source-health notes and
// warning details so the suppression is visible, not silent.
var errRetrySuppressed = errors.New("recent fetch failure; retry suppressed")

func sourceHealth(source, status string, asOf, now time.Time, maxAge time.Duration, confidence string, notes []string) rpc.SourceHealth {
	health := rpc.SourceHealth{
		Source:               source,
		Status:               status,
		AsOf:                 asOf,
		MaxAgeSeconds:        int64(maxAge.Seconds()),
		Confidence:           confidence,
		FingerprintStability: rpc.FingerprintStabilitySemanticBuckets,
		Notes:                notes,
	}
	if !asOf.IsZero() && !now.IsZero() {
		health.AgeSeconds = int64(now.Sub(asOf).Seconds())
	}
	return health
}

func sourceWarning(scope string, err error) rpc.DataWarning {
	return rpc.DataWarning{
		Code:     scope + "_unavailable",
		Scope:    scope,
		Severity: "data_quality",
		Message:  "Market-event source is unavailable: " + err.Error(),
		Impact:   "The corresponding flag remains unknown, not inactive.",
		Action:   "Retry later or inspect source health before relying on absence of this flag.",
	}
}

func NormalizeSymbols(raw []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, token := range raw {
		for part := range strings.SplitSeq(token, ",") {
			sym := wording.Code(part)
			if sym == "" || seen[sym] {
				continue
			}
			seen[sym] = true
			out = append(out, sym)
		}
	}
	slices.Sort(out)
	return out
}

func CompareSeverity(a, b string) int {
	rank := func(v string) int {
		switch v {
		case rpc.MarketEventSeverityBlock:
			return 0
		case rpc.MarketEventSeverityAct:
			return 1
		case rpc.MarketEventSeverityWatch:
			return 2
		default:
			return 3
		}
	}
	return rank(a) - rank(b)
}
