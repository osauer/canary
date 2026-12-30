// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/daemon/marketread"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// One joined worker owns checks. Reads never wake it; explicit checks and the
// due timer coalesce. Each pass admits at most eight reference quote probes and,
// when no chart read has proven it, one reference history read; derivatives,
// instrument history and analytics stay with their existing acquisition owners.
func (s *Server) startDataHealthChecks(ctx context.Context) {
	s.loadDataHealthHistory()
	state := &s.marketCaches.dataHealth
	wake := state.ArmChecks()
	s.marketCaches.dataHealthLoopWG.Go(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var lastQuoteProbeAt time.Time
		feesUnsaved := false
		for {
			manual := false
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !s.storage.productionStateDatabase {
					continue
				}
			case <-wake:
				manual = true
			}
			if ctx.Err() != nil {
				return
			}
			now := s.orderNow()
			skipQuoteProbe := !manual && !lastQuoteProbeAt.IsZero() && now.Sub(lastQuoteProbeAt) >= 0 && now.Sub(lastQuoteProbeAt) < datahealth.FeedValidity
			var result rpc.DataCheckResult
			if !skipQuoteProbe {
				state.SetCheck(rpc.DataCheckResult{StartedAt: now, Running: true, Detail: "Checking due quote capabilities; other producers retain their schedules"})
				checkCtx, cancel := context.WithTimeout(ctx, 24*time.Second)
				result = s.runDataHealthCheck(checkCtx)
				cancel()
				if result.Checked > 0 {
					lastQuoteProbeAt = s.orderNow()
				}
			}
			if s.opendBroker.opend == nil && s.brokerReadyForChecks() {
				s.checkHistorySource(ctx, s.fetchMarketHistoryDays)
			}
			persistCtx, persistCancel := context.WithTimeout(ctx, 2*time.Second)
			state.PersistHistory(persistCtx, s.coreStore, s.orderNow)
			persistCancel()
			feesCtx, feesCancel := context.WithTimeout(ctx, 10*time.Second)
			err := s.marketCaches.marketEvents.SaveBorrowFeesAfterClose(feesCtx)
			if err != nil && !feesUnsaved && ctx.Err() == nil {
				s.warnf("borrow fees: the session's last file is not saved yet; trying again every half minute: %v", err)
			}
			feesUnsaved = err != nil
			feesCancel()
			if !skipQuoteProbe {
				state.SetCheck(result)
			}
		}
	})
}

func (s *Server) requestDataHealthCheck() (rpc.DataCheckResult, error) {
	return s.marketCaches.dataHealth.RequestCheck(s.orderNow)
}

// loadDataHealthHistory restores the diagnostic chronology at start. The
// market-event authorities are attached first, so the borrow-fee receipt they
// prove can corroborate a legacy record.
func (s *Server) loadDataHealthHistory() {
	if s.coreStore == nil {
		return
	}
	var borrowFeeReceipt time.Time
	if s.marketCaches.marketEvents != nil {
		borrowFeeReceipt = s.marketCaches.marketEvents.BorrowFeeReceiptAt()
	}
	s.marketCaches.dataHealth.LoadHistory(s.coreStore, borrowFeeReceipt, s.orderNow)
}

func (s *Server) runDataHealthCheck(ctx context.Context) rpc.DataCheckResult {
	if s.opendBroker.opend != nil {
		return s.runOpenDDataCheck(ctx)
	}
	now := s.orderNow()
	result := rpc.DataCheckResult{StartedAt: now, Detail: "Source checks reuse Canary quote observations and retry windows. Instrument coverage stays with quotes and charts; other sources retain their producer schedules."}
	c := s.gatewayConnector()
	if c == nil || !c.IsReady() || c.BackendLink().Down || !s.gateway.postConnectSetupDone.Load() {
		result.Deferred = 1
		result.Detail = "Broker connection unavailable; required checks deferred. No acquisition attempted."
		result.CompletedAt = s.orderNow()
		return result
	}
	binding, ok := c.CaptureSession()
	if !ok {
		result.Deferred = 1
		result.CompletedAt = s.orderNow()
		return result
	}
	// Source checks use the existing market reference probes, never a holdings
	// inventory. Quote consumers retain all instrument-specific diagnostics.
	row := s.marketCaches.dataHealth.Feed(datahealth.QuoteSource, now, s.historicalBarFarmOutage)
	if row.State != "unknown" && now.Before(row.ValidUntil) {
		result.Reused = 1
		result.CompletedAt = s.orderNow()
		return result
	}
	result.Checked = 1
	attempts, answered, interrupted := 0, 0, false
	for _, probe := range marketread.References() {
		if attempts >= 8 || ctx.Err() != nil {
			break
		}
		attempts++
		contract := probe.Quote.Contract
		var err error
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if contract.SecType == "FUT" && contract.Expiry == "" {
			var resolved ibkr.Contract
			resolved, err = c.FrontFuture(readCtx, ibkr.Contract{Symbol: contract.Symbol, SecType: contract.SecType, Exchange: contract.Exchange, Currency: contract.Currency}, now)
			if err == nil {
				contract = displayContract(resolved)
			}
		}
		if err == nil {
			raw, _ := json.Marshal(rpc.QuoteSnapshotParams{Contract: contract, TimeoutMs: 1500})
			if q, qerr := s.handleQuoteSnapshot(readCtx, &rpc.Request{Params: raw}); qerr == nil && q != nil && q.Price != nil {
				answered++
			}
		}
		cancel()
		if !c.SessionCurrent(binding) {
			interrupted = true
			break
		}
	}
	row = s.marketCaches.dataHealth.Feed(datahealth.QuoteSource, s.orderNow(), s.historicalBarFarmOutage)
	switch row.State {
	case "limited":
		result.Limited = 1
	case "unavailable":
		result.Failed = 1
	case "unknown":
		result.Deferred = 1
	}
	// The check judges its own probes as well as the rolled-up row: a feed
	// that answered none of the reference instruments failed, whatever an
	// older line's answer leaves on the row. A session change mid-check
	// defers it instead.
	switch {
	case interrupted:
		result.Limited, result.Failed, result.Deferred = 0, 0, 1
	case attempts > 0 && answered == 0 && result.Deferred == 0:
		result.Limited, result.Failed = 0, 1
	}

	result.CompletedAt = s.orderNow()
	return result
}

// brokerReadyForChecks reports a connected, set-up broker session that a
// source check may read through.
func (s *Server) brokerReadyForChecks() bool {
	c := s.gatewayConnector()
	return c != nil && c.IsReady() && !c.BackendLink().Down && s.gateway.postConnectSetupDone.Load()
}

// historyProbe is the chart the check reads to prove the history service:
// a week of SPY daily closes, which answers on a shut market as well as an
// open one. It is a market reference, never a holding.
var historyProbe = rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1M"}

const historyProbeTimeout = 8 * time.Second

// checkHistorySource proves the history service when no chart read has done
// so within its observation window: after a start or reconnect, and after a
// quiet stretch with no chart open. Without it the source reads "Not
// checked" until a chart happens to be read, and status shows attention
// with nothing wrong. A read that
// fails or returns nothing is not repeated within the five-minute
// observation window, so a broken service is asked at most that often.
func (s *Server) checkHistorySource(ctx context.Context, fetch func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)) {
	now := s.orderNow()
	if s.marketCaches.dataHealth.Feed(datahealth.HistorySource, now, s.historicalBarFarmOutage).State != "unknown" {
		return
	}
	if !s.marketCaches.dataHealth.HistoryProbeDue(now) {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, historyProbeTimeout)
	defer cancel()
	_, _ = fetch(readCtx, historyProbe, 7, now) // the read records its own observation
}

// observeQuoteHealth records the quote source against the session the read
// ran in; the entitlement rows still come from the client's own absence table.
func (s *Server) observeQuoteHealth(contract rpc.ContractParams, q *rpc.Quote, err error, a *brokerIBKR.Adapter, binding broker.SessionBinding) {
	if a != nil && !a.Current(binding) {
		return
	}
	row := datahealth.QuoteRow(q, err, s.orderNow())
	s.attachQuoteAccess(&row, contract, a.Connector())
	s.marketCaches.dataHealth.RecordFeed(row, sessionOf(a), binding, s.orderNow, s.historicalBarFarmOutage)
}

func (s *Server) attachQuoteAccess(row *rpc.DataSourceHealth, contract rpc.ContractParams, c *ibkr.Connector) {
	if c == nil {
		return
	}
	route, _, _, err := normaliseStockQuoteContract(contract)
	if err != nil {
		return
	}
	key := ibkr.MarketDataKeyForContract(route)
	for _, access := range c.MarketDataAbsences() {
		if access.Key != key {
			continue
		}
		row.Access = &rpc.DataAccessObservation{Code: access.Code, Reason: rpc.MarketDataAccessReason(access.Code), ObservedAt: access.ObservedAt, RetryAt: access.RetryAt}
		row.NextAttempt = access.RetryAt
		row.Action = "Canary retries live access automatically when due"
	}
}
