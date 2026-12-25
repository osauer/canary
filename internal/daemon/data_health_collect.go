// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/datahealth"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// collectDataHealth reads producer caches only. It never calls a quote,
// calendar fetcher, market-event snapshot, or other acquiring RPC handler.
func (s *Server) collectDataHealth(now time.Time) ([]rpc.DataSourceHealth, string) {
	rows := make([]rpc.DataSourceHealth, 0, 40)
	scope := "unknown"
	connected := false
	if reads := s.brokerReads(); reads != nil {
		health := reads.Health()
		connected = health.Ready && !health.BackendDown
	}
	if connected {
		scope = "current"
	}
	connection := rpc.UnknownDataSource("broker_connection", "Broker connection", "IBKR", "connection", "Broker-supplied data")
	connection.CheckedAt, connection.ValidUntil = now, now.Add(datahealth.ObservationValidity)
	if connected {
		connection.State, connection.Receiving = "current", "Connected"
		connection.Availability = "available"
	} else {
		connection.State, connection.Receiving = "unavailable", "Broker unavailable"
		connection.Availability = "unavailable"
		connection.ProblemIDs = []string{"broker_connection"}
		connection.Action = "Canary reconnects automatically when the broker API is available"
	}
	rows = append(rows, connection)
	state := &s.marketCaches.dataHealth
	if state.HistoryLost() {
		row := rpc.UnknownDataSource("diagnostic_history", "Source history", "Canary", "diagnostics", "Health chronology")
		row.Detail = "Diagnostic history could not be retained; current producer observations remain separate."
		rows = append(rows, row)
	}
	for id, name := range map[string]string{"account": "Account fields", "positions": "Position and valuation data"} {
		row, ok := state.Observed(id, now)
		if !ok {
			row = rpc.UnknownDataSource(id, name, "IBKR", "account_data", "Portfolio display and assessments")
		}
		if row.Name == "" {
			row.Name, row.Provider, row.Kind = name, "IBKR", "account_data"
		}
		row.Required = true
		if !connected {
			row.DerivedFrom = []string{"broker_connection"}
		}
		rows = append(rows, row)
	}
	for _, id := range []string{datahealth.QuoteSource, datahealth.HistorySource} {
		row := state.Feed(id, now, s.historicalBarFarmOutage)
		if !connected {
			row.State, row.Receiving = "unknown", "Broker connection unavailable"
			row.Availability = "unknown"
			row.ProblemIDs = nil
			row.DerivedFrom = []string{"broker_connection"}
		}
		rows = append(rows, row)
	}
	macroFailures := s.macroSourceFailures()
	for _, source := range s.handleMacroSnapshot().Sources {
		row := rpc.UnknownDataSource("macro:"+source.ID, source.Name, "Official public source", "public_source", "Macro calendar and publications")
		row.CheckedAt, row.ReceivedAt, row.ValidUntil, row.NextAttempt = source.LastAttempt, source.LastSuccess, source.ValidUntil, source.NextAttempt
		row.LastSuccess = source.LastSuccess
		row.Availability = source.Availability
		row.Action = "Canary refreshes this source automatically"
		streak := ""
		switch {
		case source.LastAttempt.IsZero():
		case source.Availability != "available":
			row.State, row.Receiving = "unavailable", "Latest refresh failed"
			if !source.LastSuccess.IsZero() {
				row.State, row.Receiving = "limited", "Prior data · refresh failed"
			}
			row.ProblemIDs = []string{row.ID}
			// The cause is read separately from the snapshot; it must date the
			// attempt this row reports, or it belongs to another refresh.
			if failure, ok := macroFailures[source.ID]; ok && failure.FailedAt.Equal(source.LastAttempt) {
				row.Failure = &failure
				if !failure.Retryable {
					row.Action = "Canary keeps retrying, but this rejection needs a publisher or Canary change to clear"
				}
			}
			if source.ConsecutiveFailures == 1 {
				streak = "1 failed refresh"
			} else if source.ConsecutiveFailures > 1 {
				streak = fmt.Sprintf("%d consecutive failed refreshes since %s", source.ConsecutiveFailures, source.FirstFailure.UTC().Format(time.RFC3339))
			}
		case source.Stale || source.ValidUntil.IsZero() || !now.Before(source.ValidUntil):
			row.State, row.Receiving, row.ProblemIDs = "limited", "Retained data · stale", []string{row.ID}
		default:
			row.State, row.Receiving = "current", "Current retained source"
		}
		// Both values are producer-authored public-source diagnostics. Bound
		// display copy without promoting provider prose into a typed cause.
		detail := source.Detail
		if len(detail) > 512 {
			detail = detail[:512]
		}
		row.Detail = strings.Join(rpc.CompactDetails(detail, streak, source.Coverage), " · ")
		rows = append(rows, row)
	}
	rows = append(rows, datahealth.CalendarRows(s.handleMarketCalendar, now)...)
	rows = append(rows, datahealth.RegimeRows(s.regime.regimeSnapshots, s.regime.regimeSeries, now)...)
	for _, spec := range []struct{ id, name, provider string }{
		{"reg_sho_threshold", "Reg SHO threshold list", "Nasdaq"},
		{"trading_halts", "Trading halts", "Nasdaq"},
		{"borrow_fee", "Borrow fees", "IBKR"},
		{"borrow_inventory", "Shortable inventory", "IBKR"},
	} {
		id := "events:" + spec.id
		row, ok := state.Observed(id, now)
		if !ok {
			row = rpc.UnknownDataSource(id, spec.name, spec.provider, "market_events", "Market-event assessment")
		}
		if row.Name == "" {
			row.Required = true
		}
		row.Name, row.Provider, row.Kind = spec.name, spec.provider, "market_events"
		rows = append(rows, row)
	}
	rows = append(rows, earnings.DataHealth(s.earningsState.earnings, s.earningsState.releases, now),
		earnings.ReleaseListHealth(s.earningsState.releases, now))
	if row := datahealth.ReportingRow(s.handleReportingStatus, now); row != nil {
		rows = append(rows, *row)
	}
	// These owners expose retained snapshots rather than acquisition callbacks.
	// Record only their diagnostic state here; a report never requests a fetch.
	for i := range rows {
		row := &rows[i]
		if row.ID != "broker_connection" && row.ID != "reporting" && row.ID != "regime_publication" && !strings.HasPrefix(row.ID, "macro:") && !strings.HasPrefix(row.ID, "regime:") && !strings.HasPrefix(row.ID, "calendar:") && row.ID != earnings.HealthSourceID && row.ID != earnings.ReleaseListSourceID {
			continue
		}
		if row.CheckedAt.IsZero() {
			row.CheckedAt = now
		}
		state.RecordRetained(row, s.orderNow())
	}
	return rows, scope
}

// handleDataHealth serves one page of the report; it acquires nothing.
func (s *Server) handleDataHealth(p rpc.DataHealthParams) (rpc.DataHealthResult, error) {
	now := s.orderNow()
	return s.marketCaches.dataHealth.Report(p, now, func() ([]rpc.DataSourceHealth, string) {
		rows, scope := s.collectDataHealth(now)
		return s.opendDataHealth(rows, scope, now)
	})
}

func dataHealthParams(req *rpc.Request) (rpc.DataHealthParams, error) {
	var p rpc.DataHealthParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, paramsFor(api.DataHealth, &p)); err != nil {
			return p, errBadRequest("invalid health parameters")
		}
	}
	return p, nil
}

// The display subscriber already owns these lines. Capture their actual ticks
// into independent observations before UI release; this starts no subscription.
func (s *Server) observeDisplayDataHealth(snapshot ibkr.DisplaySnapshot, holds []displayHold, c *ibkr.Connector) {
	if c == nil || !c.SessionCurrent(snapshot.Session) {
		return
	}
	// The display subscriber captured the client's own session; the
	// observation is recorded against the seam's view of it.
	a := s.adapterFor(c)
	binding := a.BindingFor(snapshot.Session)
	now := s.orderNow()
	for _, hold := range holds {
		md := snapshot.Quotes[hold.cacheKey]
		if md == nil {
			continue
		}
		q := &rpc.Quote{Contract: displayContract(hold.item.contract), AsOf: now, DataType: ibkrpoll.DataTypeName(md.FeedType)}
		quotes.FillTicks(q, md)
		switch {
		case q.Last != nil:
			q.Price, q.PriceSource = q.Last, "last"
		case q.Mark != nil:
			q.Price, q.PriceSource = q.Mark, "mark"
		case q.Bid != nil && q.Ask != nil:
			q.Price, q.PriceSource = new((*q.Bid+*q.Ask)/2), "midpoint"
		case q.PrevClose != nil:
			q.Price, q.PriceSource = q.PrevClose, "prev_close"
		default:
			continue
		}
		s.observeQuoteHealth(q.Contract, q, nil, a, binding)
	}
}
