// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The daemon's side of the retained fills (fillquotes): the loop that captures
// a queued fill and polls the account's executions, and the broker reads
// behind both. The loop runs off the order path and changes nothing on it.
const (
	fillQuoteSweepEvery = time.Second
	// fillQuoteReadBudget bounds one exact-contract quote read. A quote that
	// does not arrive in time is recorded as unavailable, never retried.
	fillQuoteReadBudget = 4 * time.Second
	fillQuoteFXBudget   = 3 * time.Second
	// fillQuoteBackfillDays is the lastNDays the first poll of each broker
	// session asks for, so fills that landed while the daemon was down are
	// retained rather than waiting for the next statement. Seven is the most
	// TWS has answered (server version 203): eight and above came
	// back empty and complete without a notice, so the request is one try per
	// session beside the unchanged current-day poll, never in its place.
	fillQuoteBackfillDays = 7
	// fillQuoteReasonBackfilled marks a backfilled fill's quote: none was read,
	// because a quote taken days after the fill measures nothing.
	fillQuoteReasonBackfilled = "backfilled"
)

// fillQuoteFetch is the executions request the poll sends; the connector's
// FetchExecutionsFiltered in the daemon, a stub in tests.
type fillQuoteFetch func(ctx context.Context, account string, filter ibkrlib.ExecutionsFilter, timeout time.Duration) (ibkrlib.ExecutionsSnapshot, error)

// mandateFillsBetween rejects a poll from a departed physical broker session,
// even when its account and mode still match after a reconnect.
func (s *Server) mandateFillsBetween(scope stateio.BrokerScope, from, to time.Time) ([]rpc.FillQuoteRecord, bool) {
	rt := s.accounts.fillQuotes
	if rt == nil {
		return nil, false
	}
	p := rt.PollStatus()
	if !s.orderPreviewBrokerAuthorityCurrent(p.Authority) {
		return nil, false
	}
	fills, complete := rt.FillsBetween(scope, from, to, p.Authority)
	return fills, complete && s.orderPreviewBrokerAuthorityCurrent(p.Authority)
}

func (s *Server) fillQuoteAllClients(authority *orderPreviewBrokerAuthority, clientID int) bool {
	if authority == nil {
		return false
	}
	diagnostic, ok := s.gateway.gatewaySetup.get(authority.connectorEpoch)
	return ok && diagnostic.State == "observed" && diagnostic.Settings != nil &&
		diagnostic.Settings.MasterClientID != nil && *diagnostic.Settings.MasterClientID == clientID
}

// offerFillQuoteCapture is called after a lifecycle event is durably
// journaled. It never blocks and never fails the journal path: a full queue
// leaves the fill to the next poll. A fill whose journal row Canary owns
// (order reference or preview token) is a Canary fill; any other execution
// reaching this client's callback was placed elsewhere.
func (s *Server) offerFillQuoteCapture(ev orderbook.OrderJournalEvent) {
	if s == nil || s.accounts.fillQuotes == nil || !fillquotes.IsFill(ev) {
		return
	}
	source := rpc.FillQuoteSourceBroker
	if strings.TrimSpace(ev.OrderRef) != "" || strings.TrimSpace(ev.PreviewTokenID) != "" {
		source = rpc.FillQuoteSourceCanary
	}
	s.accounts.fillQuotes.Enqueue(fillquotes.FromJournal(ev, source))
}

// runFillQuoteLoop captures queued fills every second and polls the account's
// executions every minute while the broker session is up.
func (s *Server) runFillQuoteLoop(ctx context.Context) {
	if s == nil || s.accounts.fillQuotes == nil {
		return
	}
	sweep := time.NewTicker(fillQuoteSweepEvery)
	defer sweep.Stop()
	poll := time.NewTicker(fillquotes.PollEvery)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			s.captureQueuedFillQuotes(ctx)
		case <-poll.C:
			s.pollAccountExecutions(ctx)
			s.captureQueuedFillQuotes(ctx)
		}
	}
}

func (s *Server) captureQueuedFillQuotes(ctx context.Context) {
	s.accounts.fillQuotes.RetryCaptured()
	for ctx.Err() == nil {
		f, ok := s.accounts.fillQuotes.Pop()
		if !ok {
			return
		}
		s.captureFillQuote(ctx, f)
	}
}

// fillQuoteAccountStatus separates broker account identity from order-entry
// authority. Auto-discovered accounts use the same scope rule as broker state.
func (s *Server) fillQuoteAccountStatus(ep discover.Endpoint) rpc.TradingStatus {
	status := s.tradingStatus(ep)
	scope := s.scopeFromSnapshot(status.Account, ep.Account, status.GatewayPort, s.connectedGatewayAccount())
	status.Account, status.Mode = scope.Account, scope.Mode
	return status
}

// pollAccountExecutions asks the broker for the day's executions and queues
// every one not yet retained. Which clients' executions come back is TWS's
// decision; the report says what has been proven.
func (s *Server) pollAccountExecutions(ctx context.Context) {
	rt := s.accounts.fillQuotes
	if rt == nil {
		return
	}
	now := s.orderNow()
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.fillQuoteAccountStatus(ep)
	outcome := fillquotes.Poll[*orderPreviewBrokerAuthority]{At: now, Scope: stateio.RecordScope(status.Broker, status.Account, status.Mode), ClientID: status.ClientID}
	if !stateio.BrokerScopeAccountConcrete(status.Account) {
		outcome.Err = "account_unknown"
		rt.RecordPoll(outcome)
		return
	}
	authority, err := s.setupMarkoutBrokerAuthority()
	if err != nil {
		outcome.Err = "broker_unavailable"
		rt.RecordPoll(outcome)
		return
	}
	outcome.Authority = authority
	s.pollExecutionsFrom(ctx, status, authority.session.Epoch(), authority.connector.FetchExecutionsFiltered, outcome)
}

// pollExecutionsFrom sends the current-day request that every poll sends,
// then, once per broker session, the earlier-days request that finds fills
// the daemon missed while it was down. The current-day request's outcome is
// the poll's; the backfill only adds fills and other-client evidence. A
// backfill that did not complete is owed again next poll; an empty complete
// answer (a server that returns nothing for the field) settles it.
func (s *Server) pollExecutionsFrom(ctx context.Context, status rpc.TradingStatus, epoch uint64, fetch fillQuoteFetch, outcome fillquotes.Poll[*orderPreviewBrokerAuthority]) {
	rt := s.accounts.fillQuotes
	now := outcome.At
	authority := outcome.Authority
	pollCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), fillquotes.PollBudget)
	snap, err := fetch(pollCtx, status.Account, ibkrlib.ExecutionsFilter{}, fillquotes.PollBudget)
	cancel()
	outcome.Complete, outcome.Executions = snap.Complete, len(snap.Executions)
	if err == nil && snap.Complete && s.orderPreviewBrokerAuthorityCurrent(authority) {
		outcome.Authority = authority
		outcome.AllClients = s.fillQuoteAllClients(authority, status.ClientID)
		outcome = fillquotes.WithCoverage(rt.PollStatus(), outcome, snap.Executions, status.Account)
	}
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded):
		outcome.Err = "timeout"
	case errors.Is(err, ibkrlib.ErrIBKRUnavailable):
		outcome.Err = "broker_unavailable"
	default:
		outcome.Err = "request_failed"
		s.debugf("fill quotes: executions poll: %v", err)
	}
	for _, ev := range snap.Executions {
		if ev.Account != "" && !strings.EqualFold(strings.TrimSpace(ev.Account), strings.TrimSpace(status.Account)) {
			continue
		}
		if ev.ClientIDPresent && ev.ClientID != status.ClientID {
			outcome.OtherClientsSeen, outcome.OtherClientsSeenAt = true, now
		}
		rt.Enqueue(fillquotes.FromExecution(ev, status, now))
	}

	if err == nil && rt.BackfillDue(outcome.Scope, status.ClientID, epoch) {
		backCtx, cancelBack := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), fillquotes.PollBudget)
		back, backErr := fetch(backCtx, status.Account, ibkrlib.ExecutionsFilter{LastNDays: fillQuoteBackfillDays}, fillquotes.PollBudget)
		cancelBack()
		added := 0
		for _, ev := range back.Executions {
			if ev.Account != "" && !strings.EqualFold(strings.TrimSpace(ev.Account), strings.TrimSpace(status.Account)) {
				continue
			}
			if ev.ClientIDPresent && ev.ClientID != status.ClientID {
				outcome.OtherClientsSeen, outcome.OtherClientsSeenAt = true, now
			}
			f := fillquotes.FromExecution(ev, status, now)
			f.Record.Seen, f.Backfilled = rpc.FillQuoteSeenBackfill, true
			if rt.Enqueue(f) {
				added++
			}
		}
		switch {
		case backErr == nil && back.Complete:
			rt.MarkBackfilled(outcome.Scope, status.ClientID, epoch)
			s.infof("fill quotes: backfill of the last %d days found %d executions, %d not yet retained (broker session %d)", fillQuoteBackfillDays, len(back.Executions), added, epoch)
		default:
			s.debugf("fill quotes: backfill incomplete (complete=%v err=%v); owed again next poll", back.Complete, backErr)
		}
	}
	rt.RecordPoll(outcome)
}

// captureFillQuote reads the exact contract once, converts to base at this
// moment's FX, and retains the record whatever the read returned. A
// backfilled fill is retained with no read: its quote is unavailable with
// the reason backfilled, so it counts in the record and the visibility
// proof but never in a cost.
func (s *Server) captureFillQuote(ctx context.Context, f fillquotes.Fill) {
	rec := f.Record
	started := s.orderNow()
	if f.Backfilled {
		rec.Quote = rpc.FillQuote{Status: rpc.FillQuoteUnavailable, Reason: fillQuoteReasonBackfilled, ReadStartedAt: started.UTC(), ReadAt: started.UTC()}
		if err := s.accounts.fillQuotes.Append(f.Account, rec); err != nil {
			s.warnf("fill quote %s: %v", rec.ExecID, err)
		}
		return
	}
	read, err := s.readFillQuote(ctx, rec.Contract)
	rec.Quote = fillquotes.QuoteFromRead(read, err, rec.ExecTime, started, s.orderNow())
	rec.BaseCurrency, rec.FXRate, rec.FXSource, rec.FXReason = s.fillQuoteFX(ctx, rec.Contract.Currency)
	if err := s.accounts.fillQuotes.Append(f.Account, rec); err != nil {
		s.warnf("fill quote %s: %v", rec.ExecID, err)
	}
}

func (s *Server) readFillQuote(ctx context.Context, contract rpc.ContractParams) (fillquotes.Read, error) {
	if strings.EqualFold(strings.TrimSpace(contract.SecType), "BAG") {
		return fillquotes.Read{}, fillquotes.ErrCombination
	}
	if s.accounts.fillQuoteRead != nil {
		return s.accounts.fillQuoteRead(ctx, contract, fillQuoteReadBudget)
	}
	if contract.ConID <= 0 {
		return fillquotes.Read{}, fillquotes.ErrContractUnknown
	}
	authority, err := s.setupMarkoutBrokerAuthority()
	if err != nil {
		return fillquotes.Read{}, ibkrlib.ErrIBKRUnavailable
	}
	readCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), fillQuoteReadBudget)
	defer cancel()
	started := time.Now()
	snap, sizes, err := s.exactSessionContractQuote(readCtx, authority, contract, fillQuoteReadBudget, false, true)
	if err != nil {
		switch {
		case !s.orderPreviewBrokerAuthorityCurrent(authority):
			return fillquotes.Read{}, ibkrlib.ErrIBKRUnavailable
		case readCtx.Err() != nil || time.Since(started) >= fillQuoteReadBudget:
			// The exact read wraps its deadline as text; the budget's own
			// clock says whether the quote simply did not arrive in time.
			return fillquotes.Read{}, context.DeadlineExceeded
		}
		return fillquotes.Read{}, err
	}
	quoteAt := snap.PriceAt
	if quoteAt.IsZero() {
		quoteAt = snap.AsOf
	}
	return fillquotes.Read{Bid: snap.Bid, Ask: snap.Ask, Last: snap.Last, BidSize: sizes.Bid, AskSize: sizes.Ask, DataType: snap.DataType, QuoteAt: quoteAt}, nil
}

// fillQuoteFX returns the base currency and the base-per-contract-currency
// rate at this moment: a fresh cached rate, else a live read, else the last
// known rate within the cache lifetime.
func (s *Server) fillQuoteFX(ctx context.Context, currency string) (base string, rate *float64, source, reason string) {
	if s.accounts.fillQuoteFXRead != nil {
		return s.accounts.fillQuoteFXRead(ctx, currency)
	}
	ccy := normCcy(currency)
	if ccy == "" {
		return "", nil, "", "currency_unknown"
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	if c != nil {
		if summary := c.CachedAccountSummary(); summary != nil && summary.BaseCurrencyProvenance.Proven() {
			base = normCcy(summary.BaseCurrency)
		}
	}
	if base == "" {
		return "", nil, "", "base_currency_unknown"
	}
	if base == ccy {
		return base, new(1.0), "same_currency", ""
	}
	if s.marketCaches.fxRates != nil {
		if r, _, ok := s.marketCaches.fxRates.Get(base, ccy, fxrates.FreshWindow); ok {
			return base, &r, "cache", ""
		}
	}
	if c != nil && c.IsReady() {
		fxCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), fillQuoteFXBudget)
		defer cancel()
		if r, ok := fxrates.BasePerCurrency(fxCtx, c, base, ccy, fillQuoteFXBudget); ok && r > 0 {
			if s.marketCaches.fxRates != nil {
				s.marketCaches.fxRates.Put(base, ccy, r)
			}
			return base, &r, "live", ""
		}
	}
	if s.marketCaches.fxRates != nil {
		if r, _, ok := s.marketCaches.fxRates.Get(base, ccy, fxrates.TTL); ok {
			return base, &r, "cache_stale", ""
		}
	}
	return base, nil, "", "fx_unavailable"
}

// handleReportingCosts serves reporting.costs from the retained fill quotes
// of the current account and mode. It reads daemon.db's mirror only and
// changes nothing.
func (s *Server) handleReportingCosts(_ context.Context, req *rpc.Request) (*rpc.ReportingCostsResult, error) {
	var p rpc.ReportingCostsParams
	if err := decodeFor(api.ReportingCosts, req.Params, &p); err != nil {
		return nil, err
	}
	p.Month = strings.TrimSpace(p.Month)
	if p.Month != "" && !rpc.ValidCostsMonth(p.Month) {
		return nil, errBadRequest("month must be YYYY-MM")
	}
	now := s.orderNow()
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.fillQuoteAccountStatus(ep)
	if !stateio.BrokerScopeAccountConcrete(status.Account) {
		return nil, errBadRequest("execution costs unavailable: select one concrete broker account")
	}
	var records []rpc.FillQuoteRecord
	var poll fillquotes.Poll[*orderPreviewBrokerAuthority]
	polling := false
	if s.accounts.fillQuotes != nil {
		records = s.accounts.fillQuotes.List(status.Account, status.Mode)
		poll = s.accounts.fillQuotes.PollFor(status)
		polling = true
	}
	result := fillquotes.Costs(records, p.Month, status.Mode, status.ClientID, poll, polling, now)
	if err := rpc.ValidateReportingCostsResult(result); err != nil {
		return nil, err
	}
	return &result, nil
}

// executionVisibilityHealth is the `canary status` row, read from the same
// poll state the costs report reads; nil while the store is not bound.
func (s *Server) executionVisibilityHealth(ep discover.Endpoint) *rpc.ExecutionVisibilityHealth {
	if s == nil || s.accounts.fillQuotes == nil {
		return nil
	}
	status := s.fillQuoteAccountStatus(ep)
	v := fillquotes.Visibility(status.ClientID, s.accounts.fillQuotes.PollFor(status))
	return &v
}
