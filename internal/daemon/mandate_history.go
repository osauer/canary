// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Decision-grade daily history (internal-docs/design/mandate-risk-budget.md).
// The chart store serves what it has and labels gaps; the mandate's verdict
// must instead refuse to judge on a missing or stale series, so it keeps its
// own documents with the source time of every read. Reads go through the
// same broker fetch helper as the charts, on the background pacing lane,
// within the sixty-per-ten-minutes historical budget: at most one successful
// refresh per series per broker session, only when the series lacks the
// last completed session.

const (
	// mandateHistoryFetchDays is the calendar span one read asks for: about
	// 275 sessions, so a mixed US and European book still shares 253 dates.
	mandateHistoryFetchDays = 400
	// mandateHistoryRefreshTick is how often the worker looks for due series;
	// mandateHistoryRefreshWindow bounds one read behind the pacing queue.
	mandateHistoryRefreshTick   = time.Minute
	mandateHistoryRefreshWindow = 4 * time.Minute
)

// closeAccess hands the store of daily closes the database and the log.
func (s *Server) closeAccess() mandatebook.StoreAccess {
	return mandatebook.StoreAccess{Core: s.coreStore, Warnf: s.warnf, Infof: s.infof}
}

// mandateHistorySeries is the kept series under key.
func (s *Server) mandateHistorySeries(ctx context.Context, key string) *mandatebook.CloseSeries {
	return s.engines.mandateHistory.Get(ctx, s.closeAccess(), key)
}

// mandateHistoryForNeed is the kept series that proves to be need's.
func (s *Server) mandateHistoryForNeed(ctx context.Context, need mandatebook.SeriesNeed) *mandatebook.CloseSeries {
	return s.engines.mandateHistory.ForNeed(ctx, s.closeAccess(), need)
}

// saveMandateSeries keeps one series.
func (s *Server) saveMandateSeries(ctx context.Context, series *mandatebook.CloseSeries) error {
	return s.engines.mandateHistory.Save(ctx, s.closeAccess(), series)
}

// mandateHistoryNeedsWithRequests is what one background pass reads: the
// book's needs, then the standing requests the book does not already need.
func (s *Server) mandateHistoryNeedsWithRequests(ctx context.Context, pos *rpc.PositionsResult, base string, now time.Time) []mandatebook.SeriesNeed {
	needs := mandateHistoryNeeds(pos, base, s.registerFundLines(ctx))
	for _, req := range s.engines.mandateHistory.Requests(now) {
		if !slices.ContainsFunc(needs, func(n mandatebook.SeriesNeed) bool {
			return mandatebook.BindNeed(n).Key == mandatebook.BindNeed(req).Key
		}) {
			needs = append(needs, req)
		}
	}
	return needs
}

// mandateHistoryNeeds lists the series a positions read needs: every held
// stock and ETF (a line on mandate.ReturnsProxies reads its proxy's, the
// index, also when lines names its ISIN by leg ID), the underlying of every
// held option, the index proxy and the base currency's pair against every
// other held currency.
func mandateHistoryNeeds(pos *rpc.PositionsResult, base string, lines map[string]string) []mandatebook.SeriesNeed {
	base = normCcy(base)
	needs := map[string]mandatebook.SeriesNeed{}
	add := func(need mandatebook.SeriesNeed) {
		if existing, ok := needs[need.Key]; ok {
			if existing.Ambiguous || mandatebook.ContractsConflict(existing.Contract, need.Contract) {
				existing.Ambiguous = true
				needs[need.Key] = existing
				return
			}
			if existing.Contract.ConID > 0 {
				return
			}
			if need.Contract.PrimaryExch == "" {
				need.Contract.PrimaryExch = existing.Contract.PrimaryExch
			}
		}
		needs[need.Key] = need
	}
	add(mandatebook.IndexSeriesNeed())
	currencies := map[string]bool{}
	if pos != nil {
		for _, row := range pos.Stocks {
			if !rpc.PositionQuotesAsStock(row) || holdings.HasWarning(row.WarningDetails, bookdelta.ZeroValueStockCode) {
				continue
			}
			sym := normSym(row.Symbol)
			currencies[normCcy(row.Currency)] = true
			if mandate.ReturnsSeriesFor(sym, row.Currency, lines[mandatebook.LegID(row)]) != sym {
				continue // moved by its proxy's returns (mandate.ReturnsProxies), which the book always reads
			}
			add(mandatebook.SeriesNeed{Key: "u:" + sym, Contract: rpc.ContractParams{ConID: row.ConID, Symbol: sym, SecType: "STK", Currency: normCcy(row.Currency), Exchange: "SMART", PrimaryExch: strings.ToUpper(strings.TrimSpace(row.PrimaryExch))}})
		}
		for _, row := range pos.Options {
			sym := normSym(row.Symbol)
			add(mandatebook.SeriesNeed{Key: "u:" + sym, Contract: mandateOptionUnderlyingContract(sym, normCcy(row.Currency))})
			currencies[normCcy(row.Currency)] = true
		}
	}
	for ccy := range currencies {
		if ccy == "" || ccy == base || base == "" {
			continue
		}
		add(mandateFXNeed(base, ccy))
	}
	out := make([]mandatebook.SeriesNeed, 0, len(needs))
	for _, need := range needs {
		out = append(out, need)
	}
	slices.SortFunc(out, func(a, b mandatebook.SeriesNeed) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// mandateFXNeed is the rate series a book in base reads for a line in ccy.
// mandatebook.SeriesInput turns its closes into base units per unit of ccy.
func mandateFXNeed(base, ccy string) mandatebook.SeriesNeed {
	return mandatebook.SeriesNeed{Key: "fx:" + ccy, Contract: fxHistoryContract(base, ccy)}
}

// fxHistoryContract is the pair symbol.currency as the broker lists it. A
// pair exists one way round only (EUR.USD, never USD.EUR), in the order of
// the majors fxrates.MajorPair keeps for order pricing; asked the
// other way the broker has no such contract and the series stays missing
// for good. So a pair of two majors comes back in the listed order,
// whichever way it was asked. A pair outside those majors comes back as
// asked, as every pair did before: for it nothing here knows the listed
// order. Whoever reads the closes checks which way the pair runs
// (mandatebook.SeriesQuotedIn).
func fxHistoryContract(symbol, currency string) rpc.ContractParams {
	symbol, currency = normCcy(symbol), normCcy(currency)
	if listed, _, err := fxrates.MajorPair(symbol, currency); err == nil {
		symbol, currency = listed.Symbol, listed.Currency
	}
	// The venue is left out, as it always was: a kept series is found again
	// by this identity (mandatebook.BindNeed).
	return rpc.ContractParams{Symbol: symbol, SecType: "CASH", Currency: currency, Exchange: "IDEALPRO"}
}

// mandateOptionUnderlyingContract is the contract an option's underlying
// history is read for: a cash index (rpc.IndexUnderlyingContract: SPX, NDX,
// RUT, VIX) as the index, with the identity the replay and the market tape
// read it by; every other underlying as a stock. The broker lists no stock
// named VIX, so a stock read leaves the series missing and the verdict
// unknown.
func mandateOptionUnderlyingContract(sym, ccy string) rpc.ContractParams {
	if index, ok := rpc.IndexUnderlyingContract(sym); ok {
		index.PrimaryExch = ""
		return index
	}
	return rpc.ContractParams{Symbol: sym, SecType: "STK", Currency: ccy, Exchange: "SMART"}
}

func (s *Server) startMandateHistoryRefresh(ctx context.Context) {
	s.marketCaches.marketData.loopWG.Go(func() {
		ticker := time.NewTicker(mandateHistoryRefreshTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			s.refreshMandateHistoryOnce(ctx)
			s.refreshMandateVerdict(ctx)
			s.refreshStrategies(ctx)
		}
	})
}

// refreshMandateHistoryOnce reads every due series once, in key order, on
// the background lane. Nothing runs while the constitution carries no
// [mandate] table, so an inactive mandate costs no broker read.
func (s *Server) refreshMandateHistoryOnce(ctx context.Context) {
	if s.policies.riskPolicies == nil || !s.policies.riskPolicies.snapshot().policy.MandateActive() {
		return
	}
	c := s.brokerReads()
	if c == nil {
		return
	}
	pos, err := s.mandatePositions(ctx)
	if err != nil || pos == nil {
		return
	}
	base := ""
	if pos.Portfolio != nil {
		base = pos.Portfolio.BaseCurrency
	}
	// The core's contract first, from IBKR's record for its ISIN, so the
	// book's needs know its line and the core's read names the listing as
	// IBKR does (core_resolve.go).
	coreLine := s.coreResolve(ctx, s.policies.riskPolicies.snapshot().policy)
	needs := s.mandateHistoryNeedsWithRequests(ctx, pos, base, s.nowUTC())
	if coreLine != nil {
		needs = append(needs, coreSeriesNeed(coreLine))
	}
	for _, need := range needs {
		if ctx.Err() != nil {
			return
		}
		s.refreshMandateSeries(ctx, c, need)
	}
}

// refreshMandateSeries reads one series when it is due and the session
// budget allows: one complete read per completed market session, failed attempts
// retried after mandatebook.ReadRetryAfter up to mandatebook.ReadAttemptsPerSession.
func (s *Server) refreshMandateSeries(ctx context.Context, c mandatebook.BrokerSession, need mandatebook.SeriesNeed) {
	if need.Ambiguous {
		return
	}
	need = mandatebook.BindNeed(need)
	now := s.nowUTC()
	st := &s.engines.mandateHistory
	completed, due := st.Begin(ctx, s.closeAccess(), c, need, now)
	if !due || !s.readMandateSeries(ctx, need, now) {
		return
	}
	st.Finish(ctx, s.closeAccess(), need, completed)
}

// readMandateSeries reads one series on the background lane and keeps it.
// A failed read, other than a gateway that is down or a stop, is kept as
// the series' last failure (the broker's answer, for a hold to name) until
// a read succeeds.
func (s *Server) readMandateSeries(ctx context.Context, need mandatebook.SeriesNeed, now time.Time) bool {
	need = mandatebook.BindNeed(need)
	readCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), mandateHistoryRefreshWindow)
	fresh, err := s.fetchMandateSeries(readCtx, need, now)
	cancel()
	st := &s.engines.mandateHistory
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			st.Fail(ctx, s.closeAccess(), need, now, err)
		}
		return false
	}
	if err := s.saveMandateSeries(ctx, fresh); err != nil {
		s.warnf("mandate history %s: read %d closes but the database save failed: %v", need.Key, len(fresh.Closes), err)
	}
	st.Served(ctx, s.closeAccess(), need)
	return true
}

// fetchMandateSeries reads mandateHistoryFetchDays of daily closes through
// the charts' broker fetch helper.
func (s *Server) fetchMandateSeries(ctx context.Context, need mandatebook.SeriesNeed, now time.Time) (*mandatebook.CloseSeries, error) {
	need = mandatebook.BindNeed(need)
	if need.Ambiguous {
		return nil, errors.New("history identity is ambiguous")
	}
	fetch := s.fetchMarketHistoryDays
	if s.testSeams.marketHistoryFetchForTest != nil {
		fetch = s.testSeams.marketHistoryFetchForTest
	}
	res, err := fetch(ctx, rpc.MarketHistoryParams{Contract: need.Contract, Range: "5Y"}, -mandateHistoryFetchDays, now)
	if err != nil {
		return nil, err
	}
	return mandatebook.SeriesFromHistory(res, need, now)
}

// mandatePositions is the positions read the mandate uses: the full view
// with marks, IV, spot and FX rates, bounded by the method's own deadline.
func (s *Server) mandatePositions(ctx context.Context) (*rpc.PositionsResult, error) {
	readCtx, cancel := requestCtx(ctx, rpc.MethodPositionsList)
	defer cancel()
	if s.testSeams.positionsForTest != nil {
		return s.testSeams.positionsForTest(readCtx)
	}
	return s.handlePositionsList(readCtx, &rpc.Request{})
}
