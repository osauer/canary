// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/lendingmarket"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const lendingMarketCapacity = 30000
const lendingMarketPendingPerFamily = 150

// lendingHistoryYield spaces the worker's history reads while a chart being
// read waits. Both draw on the broker's sixty history reads per ten minutes,
// and a restart leaves every lending name unread, so an equal share would
// hold charts on old bars until the whole screen is read.
const lendingHistoryYield = time.Minute

type lendingMarketEntry struct {
	contract       rpc.ContractParams
	until, retry   time.Time
	row            rpc.LendingMarketRow
	daily          rpc.LendingMarketRow
	family         string
	quoteUntil     time.Time
	attempted      time.Time
	focusUntil     time.Time
	focusFamily    string
	focusRank      int
	pricePhaseDone bool
	brokerIdentity bool
	fullHistoryAt  time.Time
	// verdict is the broker's answer that it does not know this contract. The
	// worker stops asking while it holds; see refreshLendingMarketOnce.
	verdict *marketHistoryDefinitionMiss
}
type lendingMarketCache struct {
	mu            sync.Mutex
	entries       map[string]lendingMarketEntry
	lastFamily    string
	foregroundRun int
	// historyAt is the last history read's start; historyHeld leaves entries
	// that need one unselected. See lendingHistoryYield.
	historyAt   time.Time
	historyHeld bool
	// verdicts holds, per conID, when IBKR answered that it does not know the
	// contract; nil until loadLendingContractVerdicts has run.
	verdicts map[int]time.Time
}

func (s *Server) handleLendingMarket(ctx context.Context, req *rpc.Request) (*rpc.LendingMarketResult, error) {
	var p rpc.LendingMarketParams
	if err := decodeFor(api.LendingMarket, req.Params, &p); err != nil {
		return nil, err
	}
	symbols, err := rpc.NormalizeLendingRateSymbols(p.Symbols)
	if err != nil {
		return nil, err
	}
	if s.marketCaches.marketEvents == nil {
		s.installMarketEventCache()
	}
	bulk, health, _ := s.marketCaches.marketEvents.BorrowFees(ctx)
	now := s.now().UTC()
	rows := s.lendingMarketRowsForFamily(bulk, health, symbols, now, "named")
	return &rpc.LendingMarketResult{Kind: "lending_market", Symbols: symbols, Rows: rows}, nil
}

func (s *Server) lendingMarketRowsForFamily(bulk marketevents.BorrowFeeEntry, health rpc.SourceHealth, symbols []string, now time.Time, family string, displayed ...[]string) []rpc.LendingMarketRow {
	usable := marketevents.BorrowFeePolicyUsable(health) && !bulk.AsOf.IsZero() && !bulk.FetchedAt.IsZero() && !bulk.FetchedAt.After(now) && !bulk.AsOf.After(bulk.FetchedAt) && now.Sub(bulk.AsOf) <= 96*time.Hour
	out := make([]rpc.LendingMarketRow, 0, len(symbols))
	cache := &s.marketCaches.lendingMarket
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = map[string]lendingMarketEntry{}
	}
	focus := map[string]int{}
	if len(displayed) > 0 {
		for i, symbol := range displayed[0][:min(100, len(displayed[0]))] {
			focus[symbol] = i
		}
	}
	// Replace this family's focus set on each request; tab changes cannot grow
	// a permanent foreground universe. Other families retain their own bounded set.
	for key, e := range cache.entries {
		if e.focusFamily == family {
			_, stillFocused := focus[key]
			if !stillFocused && (e.contract.ConID <= 0 || e.attempted.IsZero()) {
				delete(cache.entries, key)
				continue
			}
			e.focusUntil = time.Time{}
			cache.entries[key] = e
		}
	}
	pending := 0
	for key, e := range cache.entries {
		if !now.Before(e.until) {
			delete(cache.entries, key)
			continue
		}
		if e.family == family && e.attempted.IsZero() && !now.Before(e.focusUntil) {
			pending++
		}
	}
	lastDay := lendingmarket.CompletedSession(now)
	for _, symbol := range symbols {
		rec := bulk.Symbols[symbol]
		id, _ := strconv.Atoi(rec.ConID)
		rank, focused := focus[symbol]
		c := rpc.ContractParams{Symbol: symbol, ConID: id, SecType: "STK", Exchange: "SMART", Currency: "USD"}
		exactFeed := usable && id > 0 && rec.Symbol == symbol && rec.Currency == "USD"
		e, exists := cache.entries[symbol]
		if !exactFeed {
			if exists && e.brokerIdentity {
				c = e.contract
			} else if focused {
				c.ConID = 0
			} else {
				out = append(out, rpc.LendingMarketRow{Symbol: symbol, Status: "unavailable", Detail: "Exact USD stock identity unavailable from borrowing feed."})
				continue
			}
		}
		if exists && exactFeed && e.contract.ConID == c.ConID && e.contract.Symbol == c.Symbol && e.contract.SecType == c.SecType && e.contract.Currency == c.Currency {
			c = e.contract
		}
		if exists && e.contract != c && !(e.brokerIdentity && !exactFeed) {
			delete(cache.entries, symbol)
			exists = false
		}
		if !exists {
			empty := rpc.LendingMarketRow{Symbol: symbol, Contract: c, Status: "pending", Detail: "Awaiting bounded background market coverage."}
			if c.ConID == 0 {
				empty.Detail = "Resolving exact USD stock identity."
			}
			if len(cache.entries) >= lendingMarketCapacity || (!focused && pending >= lendingMarketPendingPerFamily) {
				out = append(out, empty)
				continue
			}
			e = lendingMarketEntry{contract: c, family: family, row: empty, brokerIdentity: !exactFeed}
			if !focused {
				pending++
			}
		}
		if focused {
			e.focusFamily = family
			e.focusRank = rank
			e.focusUntil = now.Add(15 * time.Minute)
			e.quoteUntil = now.Add(15 * time.Minute)
		}
		e.until = now.Add(24 * time.Hour)
		if family == "named" {
			e.quoteUntil = now.Add(15 * time.Minute)
		}
		cache.entries[symbol] = e
		out = append(out, lendingMarketVisible(e, now, lastDay))
	}
	return out
}

// lendingDisplayedFocus keeps visible rows first and a bounded source-ranked
// discovery tail. A filter with one known match must not cancel all unresolved
// candidates before the worker can discover whether they also qualify.
func lendingDisplayedFocus(visible, source []string, limit int) []string {
	out := make([]string, 0, 100)
	for _, list := range [][]string{visible, source[:min(limit, len(source))]} {
		for _, symbol := range list {
			if len(out) < 100 && !slices.Contains(out, symbol) {
				out = append(out, symbol)
			}
		}
	}
	return out
}

func lendingMarketVisible(e lendingMarketEntry, now time.Time, lastDay string) rpc.LendingMarketRow {
	if !e.row.CheckedAt.After(now) && now.Before(e.row.ValidUntil) && (e.row.Price == nil || e.row.PriceKind == "intraday" || e.row.PriceKind == "delayed" || e.daily.PriceAt.Format(time.DateOnly) == lastDay) {
		return e.row
	}
	// A fresh receipt validates retained completed-session fields, not a new
	// trade. Source dates remain unchanged; stale intraday values are discarded.
	if e.daily.Price != nil && e.daily.PriceAt.Format(time.DateOnly) == lastDay && lastDay != "" {
		r := e.daily
		r.CheckedAt = now
		r.ValidUntil = now.Add(lendingmarket.Lifetime)
		return r
	}
	return rpc.LendingMarketRow{Symbol: e.contract.Symbol, Contract: e.contract, Status: "pending", Detail: "Refreshing completed-session market context."}
}

func lendingMarketDue(e lendingMarketEntry, now time.Time, lastDay string) bool {
	if e.contract.ConID <= 0 && !now.Before(e.focusUntil) {
		return false
	}
	if now.Before(e.retry) {
		return false
	}
	if e.daily.Price == nil || e.daily.PriceAt.Format(time.DateOnly) != lastDay {
		return true
	}
	return now.Before(e.quoteUntil) || (e.daily.Status != "available" && now.Sub(e.attempted) >= time.Hour)
}

// selectLendingMarket advances fairly across research families and prioritizes
// never-read candidates over retries within each family.
func selectLendingMarket(cache *lendingMarketCache, now time.Time, lastDay string) (string, lendingMarketEntry) {
	families := []string{"lending", "short_interest", "named"}
	start := slices.Index(families, cache.lastFamily) + 1
	// Three displayed jobs, then one background job when both have work.
	foregroundFirst := cache.foregroundRun < 3
	for pass := range 2 {
		foreground := foregroundFirst != (pass == 1)
		for offset := range len(families) {
			family := families[(start+offset)%len(families)]
			var symbol string
			var selected lendingMarketEntry
			for key, e := range cache.entries {
				if !now.Before(e.until) {
					delete(cache.entries, key)
					continue
				}
				focused := now.Before(e.focusUntil)
				owner := e.family
				if focused {
					owner = e.focusFamily
				}
				if owner != family || focused != foreground || !lendingMarketDue(e, now, lastDay) || cache.historyHeld && lendingReadsHistory(e, now, lastDay) {
					continue
				}
				better := symbol == ""
				if foreground {
					tier := lendingForegroundTier(e, lastDay)
					selectedTier := lendingForegroundTier(selected, lastDay)
					better = better || tier < selectedTier || (tier == selectedTier && (e.focusRank < selected.focusRank || e.focusRank == selected.focusRank && key < symbol))
				} else {
					better = better || e.attempted.Before(selected.attempted) || e.attempted.Equal(selected.attempted) && key < symbol
				}
				if better {
					symbol, selected = key, e
				}
			}
			if symbol != "" {
				cache.lastFamily = family
				if foreground {
					cache.foregroundRun++
				} else {
					cache.foregroundRun = 0
				}
				return symbol, selected
			}
		}
	}
	return "", lendingMarketEntry{}
}

func lendingForegroundTier(e lendingMarketEntry, lastDay string) int {
	if e.attempted.IsZero() {
		return 0
	}
	if e.daily.Price == nil || e.daily.PriceAt.Format(time.DateOnly) != lastDay {
		return 1
	}
	return 2
}

// One joined, background-priority worker; no fan-out from a screen read.
func (s *Server) startLendingMarketRefresh(ctx context.Context) {
	s.marketCaches.marketData.loopWG.Go(func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			s.refreshLendingMarketOnce(ctx, s.readLendingMarketContext)
		}
	})
}

type lendingMarketReader func(context.Context, lendingMarketEntry) (rpc.LendingMarketRow, rpc.LendingMarketRow, error)

// refreshLendingMarketOnce reads the next due entry. A broker verdict that it
// does not know the contract parks the entry: delisted names still listed in
// IBKR's short-stock file drew a WARN "no security definition" per name every
// five minutes (about 200 lines an hour). A verdict on a conID
// holds for lendingContractVerdictMemory across sessions and restarts; one on
// a contract without a conID holds for the broker session and at least
// marketHistoryDefinitionMissFloor.
func (s *Server) refreshLendingMarketOnce(ctx context.Context, read lendingMarketReader) {
	s.loadLendingContractVerdicts()
	now := s.now().UTC()
	cache := &s.marketCaches.lendingMarket
	waiting := s.marketHistoryWaiting(now)
	lastDay := lendingmarket.CompletedSession(now)
	cache.mu.Lock()
	cache.historyHeld = waiting && now.Sub(cache.historyAt) < lendingHistoryYield
	symbol, selected := selectLendingMarket(cache, now, lastDay)
	if symbol != "" && lendingReadsHistory(selected, now, lastDay) {
		cache.historyAt = now
	}
	verdictUntil, disowned := cache.verdictUntil(selected.contract.ConID, now)
	cache.mu.Unlock()
	if symbol == "" {
		return
	}
	if disowned || selected.verdict != nil && s.marketHistoryDefinitionMissHolds(*selected.verdict, now) {
		cache.mu.Lock()
		if current, ok := cache.entries[symbol]; ok && current.contract == selected.contract {
			current.retry = now.Add(marketHistoryDefinitionMissFloor)
			if disowned {
				current.retry = verdictUntil
			}
			if current.row.Price == nil {
				current.row = lendingContractUnknown(current.contract, now, current.retry)
			}
			cache.entries[symbol] = current
		}
		cache.mu.Unlock()
		return
	}
	// The worker records IBKR's "no security definition" answer as a
	// verdict below, so the wire echo of a delisted name is not a warning.
	readCtx := ibkrlib.WithDefinitionMissClassified(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground))
	readCtx, cancel := context.WithTimeout(readCtx, 35*time.Second)
	row, daily, historyErr := read(readCtx, selected)
	cancel()
	var verdict *marketHistoryDefinitionMiss
	if lendingContractVerdict(historyErr) {
		verdict = new(s.newMarketHistoryDefinitionMiss(s.now().UTC()))
		if row.Price == nil {
			row = lendingContractUnknown(selected.contract, verdict.At, verdict.At.Add(marketHistoryDefinitionMissFloor))
		}
	}
	cache.mu.Lock()
	if current, ok := cache.entries[symbol]; ok && current.contract == selected.contract {
		current.row = row
		current.daily = daily
		if row.Contract.ConID > 0 {
			current.contract = row.Contract
		}
		phaseOne := now.Before(selected.focusUntil) && !selected.pricePhaseDone
		current.pricePhaseDone = current.pricePhaseDone || phaseOne
		if !phaseOne && lendingNeedsHistory(selected, now, lendingmarket.CompletedSession(now)) {
			current.fullHistoryAt = s.now().UTC()
		}
		current.attempted = s.now().UTC()
		current.retry = s.now().Add(lendingmarket.Lifetime)
		if phaseOne && daily.Price != nil {
			current.retry = s.now()
		}
		current.verdict = verdict
		if verdict != nil {
			current.retry = verdict.At.Add(marketHistoryDefinitionMissFloor)
		}
		cache.entries[symbol] = current
	}
	record := verdict != nil && selected.contract.ConID > 0
	if record {
		cache.verdicts[selected.contract.ConID] = verdict.At
	}
	cache.mu.Unlock()
	if record {
		s.persistLendingContractVerdicts(ctx, verdict.At)
	}
}

// lendingContractVerdict reports the broker's answer that it does not know a
// contract, which holds for the broker session: no security definition or an
// inactive symbol for the exact conID, or the historical service's "Unknown
// contract" (code 162) for one that did resolve.
func lendingContractVerdict(err error) bool {
	if marketHistoryVerdict(err) {
		return true
	}
	hErr, ok := errors.AsType[*ibkrlib.HistoricalRequestError](err)
	return ok && hErr.Code == 162 && strings.Contains(strings.ToUpper(hErr.Message), "UNKNOWN CONTRACT")
}

func lendingContractUnknown(c rpc.ContractParams, now, until time.Time) rpc.LendingMarketRow {
	return rpc.LendingMarketRow{Symbol: c.Symbol, Contract: c, Status: "unavailable", CheckedAt: now, ValidUntil: until, Detail: "IBKR does not recognise this contract."}
}

type lendingIdentityResolver interface {
	CaptureSession() (ibkrlib.ConnectorSessionBinding, bool)
	SessionCurrent(ibkrlib.ConnectorSessionBinding) bool
	ResolveOrderContractForSession(context.Context, ibkrlib.ConnectorSessionBinding, ibkrlib.Contract, time.Duration) (ibkrlib.ResolvedOrderContract, error)
}

func resolveLendingMarketIdentity(ctx context.Context, source rpc.ContractParams, c lendingIdentityResolver) (rpc.ContractParams, error) {
	if c == nil {
		return source, errors.New("gateway unavailable")
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return source, errors.New("gateway unavailable")
	}
	resolved, err := c.ResolveOrderContractForSession(ctx, binding, ibkrlib.Contract{Symbol: source.Symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}, 4*time.Second)
	if err != nil {
		return source, err
	}
	r := resolved.Contract
	if !c.SessionCurrent(binding) || r.ConID <= 0 || r.Symbol != source.Symbol || r.SecType != "STK" || r.Currency != "USD" {
		return source, errors.New("exact stock identity unavailable")
	}
	out := rpc.ContractParams{Symbol: r.Symbol, ConID: r.ConID, SecType: r.SecType, Currency: r.Currency, Exchange: r.Exchange, PrimaryExch: r.PrimaryExch, LocalSymbol: r.LocalSymbol, TradingClass: r.TradingClass}
	if !usChartCalendar(out) {
		return source, errors.New("unsupported stock calendar")
	}
	return out, nil
}

// readLendingMarketContext also returns the history read's error, so the
// worker can tell a broker verdict on the contract from a transient failure.
func (s *Server) readLendingMarketContext(ctx context.Context, e lendingMarketEntry) (rpc.LendingMarketRow, rpc.LendingMarketRow, error) {
	c := e.contract
	now := s.now().UTC()
	if c.ConID <= 0 {
		connector := s.gatewayConnector()
		if connector == nil {
			return lendingIdentityUnavailable(c, now), rpc.LendingMarketRow{}, nil
		}
		resolved, err := resolveLendingMarketIdentity(ctx, c, connector)
		if err != nil {
			return lendingIdentityUnavailable(c, s.now().UTC()), rpc.LendingMarketRow{}, nil
		}
		c = resolved
	}
	phaseOne := now.Before(e.focusUntil) && !e.pricePhaseDone
	daily := e.daily
	var historyErr error
	if lendingReadsHistory(e, now, lendingmarket.CompletedSession(now)) {
		rangeName := "1Y"
		readCtx := ctx
		cancel := func() {}
		if phaseOne {
			rangeName = "1M"
			readCtx, cancel = context.WithTimeout(ctx, 8*time.Second)
		}
		var h *rpc.MarketHistoryResult
		h, historyErr = s.marketHistoryRequest(readCtx, rpc.MarketHistoryParams{Contract: c, Range: rangeName})
		cancel()
		fresh := lendingmarket.Project(c, h, nil, s.now().UTC())
		daily = lendingmarket.RetainCompletedPrice(daily, fresh, lendingmarket.CompletedSession(s.now().UTC()))
	}
	daily.CheckedAt = s.now().UTC()
	daily.ValidUntil = daily.CheckedAt.Add(lendingmarket.Lifetime)
	row := daily
	// A contract the broker just disowned is not quoted either.
	if ctx.Err() == nil && now.Before(e.quoteUntil) && !lendingContractVerdict(historyErr) {
		raw, _ := json.Marshal(rpc.QuoteSnapshotParams{Contract: c, TimeoutMs: 1500})
		q, _ := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
		row = lendingmarket.OverlayQuote(daily, c, q, s.now().UTC())
		if daily.Price == nil && row.PriceKind == "close" {
			daily = row
		}
	}
	return row, daily, historyErr
}

func lendingIdentityUnavailable(c rpc.ContractParams, now time.Time) rpc.LendingMarketRow {
	return rpc.LendingMarketRow{Symbol: c.Symbol, Contract: c, Status: "unavailable", CheckedAt: now, ValidUntil: now.Add(lendingmarket.Lifetime), Detail: "Exact USD stock identity could not be resolved."}
}

// lendingReadsHistory reports whether reading the entry now asks the broker's
// history service: its first price read, or missing completed-session fields.
func lendingReadsHistory(e lendingMarketEntry, now time.Time, lastDay string) bool {
	return now.Before(e.focusUntil) && !e.pricePhaseDone || lendingNeedsHistory(e, now, lastDay)
}

func lendingNeedsHistory(e lendingMarketEntry, now time.Time, lastDay string) bool {
	return e.daily.Price == nil || e.daily.PriceAt.Format(time.DateOnly) != lastDay || (e.daily.Status != "available" && (e.fullHistoryAt.IsZero() || now.Sub(e.fullHistoryAt) >= time.Hour))
}
