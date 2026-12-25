// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func (s *Server) observedDataHealth(id string, now time.Time) (rpc.DataSourceHealth, bool) {
	s.marketCaches.dataHealth.mu.Lock()
	o, ok := s.marketCaches.dataHealth.observations[id]
	s.marketCaches.dataHealth.mu.Unlock()
	if !ok {
		return rpc.DataSourceHealth{}, false
	}
	row := o.row
	if o.broker && (o.session == nil || !o.session.Current(o.binding) || o.session.Health().BackendDown) {
		row.State, row.Receiving = "unknown", "Previous session observation"
		row.Detail = "Current availability is unverified after a broker session change. Previous observations are diagnostic history."
		row.ProblemIDs = nil
		row.Action = "Awaiting current-session producer check"
		row.Availability, row.Usability = "unknown", ""
		row.UsabilityReason = ""
	} else if !row.ValidUntil.IsZero() && !now.Before(row.ValidUntil) {
		row.State, row.Receiving = "unknown", "Last observation expired"
		row.Detail = "No current producer observation. Historical data mode and failure do not establish current availability."
		row.ProblemIDs = nil
		row.Availability, row.Usability = "unknown", ""
		row.UsabilityReason = ""
	}
	var truncated bool
	row.History, truncated = retainDataHealthHistory(slices.Clone(row.History), now)
	row.HistoryTruncated = row.HistoryTruncated || truncated
	return row, true
}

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
	connection.CheckedAt, connection.ValidUntil = now, now.Add(dataHealthObservationValidity)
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
	s.marketCaches.dataHealth.mu.Lock()
	historyUnavailable := s.marketCaches.dataHealth.historyUnavailable
	s.marketCaches.dataHealth.mu.Unlock()
	if historyUnavailable {
		row := rpc.UnknownDataSource("diagnostic_history", "Source history", "Canary", "diagnostics", "Health chronology")
		row.Detail = "Diagnostic history could not be retained; current producer observations remain separate."
		rows = append(rows, row)
	}
	for id, name := range map[string]string{"account": "Account fields", "positions": "Position and valuation data"} {
		row, ok := s.observedDataHealth(id, now)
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
	for _, id := range []string{quoteSourceID, historySourceID} {
		row := s.feedDataHealth(id, now)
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
	rows = append(rows, s.calendarDataHealth(now)...)
	rows = append(rows, s.regimeDataHealth(now)...)
	for _, spec := range []struct{ id, name, provider string }{
		{"reg_sho_threshold", "Reg SHO threshold list", "Nasdaq"},
		{"trading_halts", "Trading halts", "Nasdaq"},
		{"borrow_fee", "Borrow fees", "IBKR"},
		{"borrow_inventory", "Shortable inventory", "IBKR"},
	} {
		id := "events:" + spec.id
		row, ok := s.observedDataHealth(id, now)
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
	if row := reportingDataHealth(s.handleReportingStatus, now); row != nil {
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
		s.recordDataHealth(*row, nil, broker.SessionBinding{}, false)
		s.marketCaches.dataHealth.mu.Lock()
		history := s.marketCaches.dataHealth.observations[row.ID].row
		row.FirstObserved, row.LastSuccess = history.FirstObserved, history.LastSuccess
		row.History, row.HistoryTruncated = slices.Clone(history.History), history.HistoryTruncated
		s.marketCaches.dataHealth.mu.Unlock()
	}
	return rows, scope
}

// Statement health uses the reporting handler's full read budget. A short
// inventory timeout must not turn a valid full-year projection into a storage
// warning; actual failed reads still publish the handler's unavailable verdict.
func reportingDataHealth(read func(context.Context) (*rpc.ReportingStatusResult, error), now time.Time) *rpc.DataSourceHealth {
	timing, _ := rpc.LookupMethodTiming(rpc.MethodReportingStatus)
	ctx, cancel := context.WithTimeout(context.Background(), timing.DaemonTimeout)
	defer cancel()
	report, err := read(ctx)
	if err != nil || report == nil {
		return nil
	}
	row := rpc.UnknownDataSource("reporting", "Broker statements", "IBKR Flex", "reporting", "Reconciliation", "Performance review")
	row.CheckedAt, row.ReceivedAt, row.SourceAt = report.Broker.LastAttempt, report.Broker.LastSuccess, report.Evidence.CoverageTo
	row.SourceTimeKind, row.NextAttempt, row.Action, row.Detail = "coverage_end", report.Broker.NextAttempt, report.Action, report.Reason
	switch report.State {
	case rpc.ReportingStateCurrent:
		row.State, row.Receiving = "current", "Current"
	case rpc.ReportingStateUnavailable, rpc.ReportingStateActionRequired:
		row.State, row.Receiving = "unavailable", reportingActionReceivingLabel(report.Reason)
	default:
		row.State, row.Receiving = "limited", "Coverage incomplete"
	}
	if row.State == "limited" && statementWaitIsScheduled(report, now) {
		row.State, row.Receiving = "not_due", "As scheduled"
	}
	if row.State == "limited" && report.Reason == rpc.ReportingReasonBrokerMaintenance {
		row.Receiving = "IBKR scheduled maintenance"
		// Maintenance explains the statement it delays, not a gap that was
		// already there: an older missing statement stays a concern.
		if statementMaintenanceCoversGap(report.Evidence.CoverageTo, now) {
			row.Cause = rpc.DataHealthCauseUpstreamMaintenance
		}
	}
	if row.State != "current" && row.State != "not_due" {
		row.ProblemIDs = []string{row.ID}
	}
	return &row
}

func reportingActionReceivingLabel(reason string) string {
	switch reason {
	case rpc.ReconReportReasonFlexDisabled:
		return "Not set up · run canary setup reporting"
	case rpc.ReconReportReasonQueryMissing, rpc.ReconReportReasonTokenMissing:
		return "Setup incomplete · run canary setup reporting"
	case rpc.ReconReportReasonTokenExpired:
		return "Token expired · run canary setup reporting"
	default:
		return "Action required"
	}
}

// statementWaitIsScheduled reports the wait before Canary's own first Flex
// check of the day when nothing is overdue. After New York midnight a new
// statement is due that no check has had a turn at, so coverage through the
// session before it is on schedule. The broker check reports the same wait
// from local midnight, hours earlier; then the newest due statement is the
// one yesterday morning's check already tried for, and it must be in. An
// older gap is never on schedule.
func statementWaitIsScheduled(report *rpc.ReportingStatusResult, now time.Time) bool {
	if report.Broker.State != rpc.ReconReportStateWaiting || report.Broker.Reason != rpc.ReconReportReasonBeforeDailyWindow ||
		report.Reason != rpc.ReconReportReasonBeforeDailyWindow {
		return false
	}
	return statementCoverageOnSchedule(report.Evidence.CoverageTo, now)
}

// statementMaintenanceCoversGap reports whether the only statement missing
// is the one the maintenance window delays: coverage reaches the session
// before the newest due statement.
func statementMaintenanceCoversGap(coverage, now time.Time) bool {
	if coverage.IsZero() {
		return false
	}
	target := flexstatements.LatestCompletedDate(now)
	previous := flexstatements.LatestCompletedDate(time.Date(target.Year(), target.Month(), target.Day(), 12, 0, 0, 0, flexstatements.ReportingLocation()))
	return !coverage.Before(previous)
}

// statementCoverageOnSchedule reports whether coverage reaches every
// statement a daily check has already had its turn at.
func statementCoverageOnSchedule(coverage, now time.Time) bool {
	if coverage.IsZero() {
		return false
	}
	target, first := flexstatements.DailyWindow(now)
	if first.After(now) {
		first = first.AddDate(0, 0, -1)
	}
	if flexstatements.LatestCompletedDate(first).Equal(target) {
		// The last check ran after target was due and should have it.
		return !coverage.Before(target)
	}
	previous := flexstatements.LatestCompletedDate(time.Date(target.Year(), target.Month(), target.Day(), 12, 0, 0, 0, flexstatements.ReportingLocation()))
	return !coverage.Before(previous)
}

// regimeHealthSource is one regime indicator as the data-health page reads it:
// its provider, and what the current publication says about it.
type regimeHealthSource struct {
	id, name, provider string
	meta               rpc.RegimeIndicatorMeta
	status             string
	cadence            string
	gammaQuality       *rpc.GammaSignalQuality
	// pending is set when the row is overdue only because its official
	// publisher has not yet released the close its schedule requires.
	pending *regimecore.PublicationPending
}

// regimeHealthSources lists the indicators in the publication's order.
func regimeHealthSources() []regimeHealthSource {
	return []regimeHealthSource{
		{id: "vix_term", name: "Volatility term-structure data", provider: "IBKR"}, {id: "vvix", name: "Volatility-of-volatility daily series", provider: "Cboe"},
		{id: "hyg_spy", name: "Credit/equity comparison data", provider: "IBKR"}, {id: "credit", name: "Credit spreads", provider: "FRED"},
		{id: "funding", name: "Funding rates", provider: "Federal Reserve / New York Fed"}, {id: "fx", name: "Foreign-exchange data", provider: "IBKR"},
		{id: "gamma", name: "Option prices, Greeks and open interest", provider: "IBKR · Canary gamma"}, {id: "breadth", name: "S&P 500 membership and breadth", provider: "Canary breadth"},
	}
}

// regimeDataHealth is the publication's row and one row for each of its
// indicators.
func (s *Server) regimeDataHealth(now time.Time) []rpc.DataSourceHealth {
	sources := regimeHealthSources()
	publication, publicationCurrent := s.regimePublicationHealth(now, sources)
	rows := []rpc.DataSourceHealth{publication}
	for _, source := range sources {
		rows = append(rows, s.regimeSourceHealth(source, publicationCurrent, now))
	}
	return rows
}

// regimePublicationHealth reads the current regime publication into the
// sources and returns its own row, and whether it is fresh. Without a
// publication the sources stay as they are and the row unknown.
func (s *Server) regimePublicationHealth(now time.Time, sources []regimeHealthSource) (rpc.DataSourceHealth, bool) {
	publication := rpc.UnknownDataSource("regime_publication", "Regime publication", "Canary", "analytics_publication", "Regime assessment")
	publicationCurrent := false
	if s.regime.regimeSnapshots == nil {
		return publication, false
	}
	view, err := s.regime.regimeSnapshots.Current()
	if err != nil || view.Snapshot == nil {
		return publication, false
	}
	publication.CheckedAt = now
	publication.ValidUntil = now.Add(dataHealthObservationValidity)
	publication.State, publication.Receiving = "current", "Published"
	publicationCurrent = view.Health.Status == rpc.RegimeAuthorityFresh && view.Health.FailureCode == rpc.RegimeAuthorityFailureNone
	if view.Health.LastSuccessAt != nil {
		publication.ReceivedAt, publication.LastSuccess = *view.Health.LastSuccessAt, *view.Health.LastSuccessAt
	}
	if view.Health.Status != rpc.RegimeAuthorityFresh || view.Health.FailureCode != rpc.RegimeAuthorityFailureNone {
		publication.State, publication.Receiving = "limited", "Prior publication · refresh outstanding"
		publication.Detail = string(view.Health.FailureCode)
		publication.ProblemIDs = []string{publication.ID}
	}
	publication.Action = "Managed by Canary's regime publication owner"
	r := view.Snapshot
	if r.GammaZero.Envelope.Result != nil {
		sources[6].gammaQuality = r.GammaZero.Envelope.Result.Quality
	}
	metas := []rpc.RegimeIndicatorMeta{r.VIXTermStructure.RegimeIndicatorMeta, r.VolOfVol.RegimeIndicatorMeta, r.HYGSPYDivergence.RegimeIndicatorMeta, r.CreditSpreads.RegimeIndicatorMeta, r.FundingStress.RegimeIndicatorMeta, r.USDJPY.RegimeIndicatorMeta, r.GammaZero.RegimeIndicatorMeta, r.Breadth.RegimeIndicatorMeta}
	statuses := []string{r.VIXTermStructure.Status, r.VolOfVol.Status, r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status, r.USDJPY.Status, r.GammaZero.Status, r.Breadth.Status}
	for i := range sources {
		sources[i].meta, sources[i].status = metas[i], statuses[i]
	}
	// Reuse the producer's pure schedule classifiers at read time. A
	// cached not_due verdict cannot remain valid after its venue opens.
	at := marketcal.NYTime(now)
	sources[0].cadence = regimecore.VIXTermCadenceClass(r, at)
	sources[1].cadence = regimecore.VolOfVolCadenceClass(r, at)
	sources[5].cadence = regimecore.USDJPYCadenceClass(r, at)
	sources[6].cadence = regimecore.GammaCadenceClass(r, at)
	sources[7].cadence = regimecore.BreadthCadenceClass(r, at)
	// Name an upstream publication gap only from a current
	// publication: an older one read the publisher's file too long
	// ago to say what it holds now.
	if publicationCurrent {
		if pending, ok := regimecore.VIXTermPublicationPending(r, at); ok {
			sources[0].pending = &pending
		}
		if pending, ok := regimecore.VolOfVolPublicationPending(r, at); ok {
			sources[1].pending = &pending
		}
	}
	return publication, publicationCurrent
}

// regimeSourceHealth is one indicator's row: its freshness by its own
// schedule, then its availability, then what holds it back.
func (s *Server) regimeSourceHealth(source regimeHealthSource, publicationCurrent bool, now time.Time) rpc.DataSourceHealth {
	row := rpc.UnknownDataSource("regime:"+source.id, source.name, source.provider, "analytics_input", "Regime assessment")
	m := source.meta
	if m.AsOf != nil {
		row.SourceAt, row.SourceDate, row.Receiving = m.AsOf.Time, m.AsOf.Date, m.AsOf.Label
		row.SourceTimeKind = "producer_observation"
	}
	applyRegimeFreshness(&row, source, now)
	if source.status == "unavailable" || source.status == "error" {
		row.State, row.Receiving = "unavailable", "Unavailable"
		row.Availability = "unavailable"
	}
	if source.id == "gamma" {
		applyGammaUsability(&row, source.gammaQuality, publicationCurrent)
	}
	if row.State == "limited" || row.State == "unavailable" {
		row.ProblemIDs = []string{row.ID}
	}
	row.Action = "Managed by the existing analytics producer"
	if p := source.pending; p != nil && row.State == "limited" {
		applyPublicationPending(&row, *p, now)
	}
	s.applyRegimeSeriesRefusal(&row, source.id, now)
	return row
}

// applyRegimeFreshness grades the row by the indicator's freshness, the
// schedule read now overriding the class it was published with.
func applyRegimeFreshness(row *rpc.DataSourceHealth, source regimeHealthSource, now time.Time) {
	m := source.meta
	if m.Freshness == nil {
		return
	}
	class := m.Freshness.Class
	if source.cadence != "" {
		class = source.cadence
	}
	switch class {
	case rpc.RegimeFreshnessFresh:
		row.State = "current"
		if row.SourceAt.IsZero() || row.SourceAt.After(now) || m.Freshness.MaxAgeSeconds <= 0 {
			row.State = "unknown"
		} else if now.Sub(row.SourceAt) > time.Duration(m.Freshness.MaxAgeSeconds)*time.Second {
			row.State = "limited"
			row.Receiving = "Stale producer observation"
		}
	case rpc.RegimeFreshnessNotDue:
		row.State, row.Receiving = "not_due", "As scheduled"
		row.CadenceState = "not_due"
		if m.Freshness.NextDueAt != nil && now.Before(*m.Freshness.NextDueAt) {
			row.NextAttempt = *m.Freshness.NextDueAt
		}
		// Gamma recomputes only inside the regular options session, so a
		// not-due snapshot becomes due at the next open. The time belongs
		// on this row only: RegimeFreshness.NextDueAt is the daily-close
		// boundary that lifecycle and history evaluate.
		if source.id == "gamma" {
			if next, ok := marketcal.USOptionsNextOpen(now); ok {
				row.NextAttempt = next
			}
		}
	case rpc.RegimeFreshnessStale, rpc.RegimeFreshnessOverdue, rpc.RegimeFreshnessPending:
		row.State = "limited"
		if class == rpc.RegimeFreshnessOverdue {
			row.CadenceState = "overdue"
		}
		if class == rpc.RegimeFreshnessPending {
			row.CadenceState = "pending"
		}
	}
}

// applyGammaUsability says what the gamma quality gates allow the row's figure
// to be used for; a figure they hold back limits the row.
func applyGammaUsability(row *rpc.DataSourceHealth, q *rpc.GammaSignalQuality, publicationCurrent bool) {
	row.Usability = "unknown"
	if q == nil {
		return
	}
	switch q.Rankability {
	case rpc.GammaRankabilityRankable:
		if publicationCurrent && row.State == "current" {
			row.Usability = "usable"
		}
	case rpc.GammaRankabilityContextOnly:
		row.Usability = "limited"
	case rpc.GammaRankabilityBlocked, rpc.GammaRankabilityUnavailable:
		row.Usability = "blocked"
	}
	if row.Usability == "blocked" || row.Usability == "limited" {
		row.UsabilityReason = "Gamma quality gates permit context only"
		if row.Usability == "blocked" {
			row.UsabilityReason = "Gamma quality gates block analytical use"
		}
		if row.State != "unavailable" {
			row.State = "limited"
		}
		row.Receiving = row.UsabilityReason
	}
}

// applyPublicationPending names the official publisher a limited row waits for.
func applyPublicationPending(row *rpc.DataSourceHealth, p regimecore.PublicationPending, now time.Time) {
	row.OfficialDate, row.PendingSince = p.OfficialDate, p.Since
	row.Receiving = p.Receiving()
	// A late publication is an expected delay for as long as the
	// volatility inputs may be served at all (the cluster's age
	// bound). Past that the file has simply stopped: the row keeps
	// its facts and counts as a concern.
	if maxAge := time.Duration(rpc.RegimeSourceMaxAgeSeconds("vol")) * time.Second; now.Sub(p.Since) < maxAge {
		row.Cause = rpc.DataHealthCauseUpstreamPublicationPending
		row.Action = "Nothing to fix locally: Canary re-reads " + p.Publisher + "'s file on every regime refresh and the row recovers once " + p.Publisher + " publishes"
	} else {
		row.Action = p.Publisher + " has not published " + p.Series + " for longer than Canary serves it; check the publisher's file and Canary's access to it"
	}
}

// applyRegimeSeriesRefusal shows a publisher that refuses the official daily
// series behind the row: they are read through one cache, so a refusal shows
// here, not only in the log.
func (s *Server) applyRegimeSeriesRefusal(row *rpc.DataSourceHealth, id string, now time.Time) {
	switch id {
	case "vix_term":
		// Cboe's close is read and served only once VIX3M stops
		// disseminating; in session the row runs on the gateway's ticks
		// and a refusal of the close says nothing about them.
		if !regimecore.VIX3MDisseminating(marketcal.NYTime(now)) {
			s.regime.regimeSeries.ApplyRefusal(row, now, "CBOE_VIX3M")
		}
	case "vvix":
		s.regime.regimeSeries.ApplyRefusal(row, now, "CBOE_VVIX")
	case "credit":
		s.regime.regimeSeries.ApplyRefusal(row, now, regimecore.FREDSeriesHYOAS, regimecore.FREDSeriesIGOAS)
	case "funding":
		s.regime.regimeSeries.ApplyRefusal(row, now, regimecore.FREDSeriesCP3M, regimecore.FREDSeriesTBill3M)
	}
}

// Pages are immutable for their short retention window. Concurrent refreshes
// cannot join source rows from different revisions in a consumer's report.
func (s *Server) handleDataHealth(p rpc.DataHealthParams) (rpc.DataHealthResult, error) {
	now := s.orderNow()
	state := &s.marketCaches.dataHealth
	state.mu.Lock()
	var full rpc.DataHealthResult
	if p.Revision != "" {
		full = state.reports[p.Revision]
		if now.Sub(full.AsOf) > 2*time.Minute {
			delete(state.reports, p.Revision)
			full = rpc.DataHealthResult{}
		}
	} else if now.Sub(state.latest.AsOf) < 5*time.Second {
		full = state.latest
	}
	state.mu.Unlock()
	if full.Revision == "" {
		if p.Revision != "" {
			return rpc.DataHealthResult{}, errBadRequest("health revision expired; restart pagination")
		}
		rows, scope := s.collectDataHealth(now)
		rows, scope = s.opendDataHealth(rows, scope, now)
		var err error
		full, err = finalizeDataHealth(rows, scope, now, rpc.DataHealthParams{})
		if err != nil {
			return full, err
		}
		full.Sources, full.Offset, full.NextOffset, full.Complete = rows, 0, nil, true
		state.mu.Lock()
		if state.reports == nil {
			state.reports = map[string]rpc.DataHealthResult{}
		}
		for id, r := range state.reports {
			if now.Sub(r.AsOf) > 2*time.Minute {
				delete(state.reports, id)
			}
		}
		// A burst of readers cannot retain an unbounded number of snapshots.
		if len(state.reports) >= 32 {
			oldestID := ""
			for id, r := range state.reports {
				if oldestID == "" || r.AsOf.Before(state.reports[oldestID].AsOf) {
					oldestID = id
				}
			}
			delete(state.reports, oldestID)
		}
		check := state.checkResult
		if !check.StartedAt.IsZero() {
			full.Check = &check
		}
		state.reports[full.Revision], state.latest = full, full
		state.mu.Unlock()
	}
	// The retained report is immutable and already sorted, summarized and
	// fingerprinted. Paginate that revision without rebuilding its catalogue.
	if p.Offset < 0 || p.Offset > len(full.Sources) || p.Limit < 0 || p.Limit > 64 {
		return rpc.DataHealthResult{}, errBadRequest("health page requires a valid offset and limit <= 64")
	}
	limit := p.Limit
	if limit == 0 {
		limit = 24
	}
	end := min(len(full.Sources), p.Offset+limit)
	page := full
	page.Sources = slices.Clone(full.Sources[p.Offset:end])
	if page.Sources == nil {
		page.Sources = []rpc.DataSourceHealth{}
	}
	page.Concerns = slices.Clone(full.Concerns)
	page.Offset, page.NextOffset, page.Complete = p.Offset, nil, end == len(full.Sources)
	if !page.Complete {
		page.NextOffset = &end
	}
	return fitDataHealthPage(page)
}

// usTradingHaltsWatched reports whether US equities can trade at the
// instant: any phase of the US stock trade day, which since 2026-12-06
// includes the night session from 21:00 New York. Outside it no halt can
// matter, so a stale or failing halts feed is not due (Nasdaq's feed goes
// quiet on a Saturday). The
// five minutes before a night session count too: the exchanges declare
// corporate-action halts for the night at about 20:55. A calendar that
// cannot vouch for the instant keeps it watched.
func usTradingHaltsWatched(at time.Time) bool {
	cal := marketcal.New()
	phase, _, known := cal.USEquityPhaseAt(at)
	if !known || phase != marketcal.PhaseClosed {
		return true
	}
	next, _, known := cal.USEquityPhaseAt(at.Add(5 * time.Minute))
	return known && next == marketcal.PhaseOvernight
}

func (s *Server) observeEventHealth(result rpc.MarketEventsResult, session broker.Session, binding broker.SessionBinding) {
	for _, health := range result.SourceHealth {
		row := projectSourceHealth("events:"+health.Source, strings.ReplaceAll(health.Source, "_", " "), "Canary market events", "market_events", health, result.AsOf, "Market-event assessment")
		for i := range row.DerivedFrom {
			row.DerivedFrom[i] = "events:" + row.DerivedFrom[i]
		}
		if health.MaxAgeSeconds > 0 {
			row.ValidUntil = result.AsOf.Add(time.Duration(health.MaxAgeSeconds) * time.Second)
			if health.Source == "borrow_inventory" && !health.AsOf.IsZero() {
				row.ValidUntil = health.AsOf.Add(time.Duration(health.MaxAgeSeconds) * time.Second)
			}
		}
		if health.Source == "trading_halts" && (row.State == "limited" || row.State == "unavailable") && !usTradingHaltsWatched(result.AsOf) {
			row.State, row.Receiving, row.CadenceState = "not_due", "Not needed while US markets are closed", "not_due"
			row.ProblemIDs = nil
		}
		if health.Source == "borrow_inventory" {
			if session == nil || !session.Current(binding) || session.Health().BackendDown {
				row.State, row.Availability, row.Receiving = "unknown", "unknown", "Previous session observation"
				row.ProblemIDs = nil
			}
			s.recordDataHealth(row, session, binding, true)
		} else {
			s.recordDataHealth(row, nil, broker.SessionBinding{}, false)
		}
	}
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

func authoritativeHealthVerdict(h *rpc.HealthResult) rpc.HealthVerdict {
	if h.GatewayPhase == rpc.GatewayPhaseConnecting || h.GatewayPhase == rpc.GatewayPhaseAPINotReady {
		return rpc.HealthVerdict{State: "STARTING", Reason: "Broker API handshake is incomplete"}
	}
	if h.GatewayPhase == rpc.GatewayPhasePortRejecting {
		return rpc.HealthVerdict{State: "OFFLINE", Reason: "Broker API port accepts connections and drops them before the handshake"}
	}
	if !h.Connected || h.GatewayPhase == rpc.GatewayPhaseBackendLinkDown {
		return rpc.HealthVerdict{State: "OFFLINE", Reason: "Broker data connection unavailable"}
	}
	if len(h.DataFarms) > 0 {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Broker data farm issue"}
	}
	for _, sub := range h.Subsystems {
		if sub.Status == "unavailable" || sub.Status == "error" || sub.Status == "degraded" {
			return rpc.HealthVerdict{State: "ATTENTION", Reason: sub.Name + " requires attention"}
		}
	}
	if h.GatewayTLS != h.NegotiatedTLS {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Broker TLS differs from the configured connection"}
	}
	if h.Members.Source != "" && h.Members.RefreshState != "" && h.Members.RefreshState != "healthy" {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "S&P 500 membership refresh requires attention"}
	}
	if h.Trading.Mode != "" && h.Trading.Mode != config.TradingModeDisabled && h.Trading.Blocked {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Trading is blocked by the existing local gates"}
	}
	if h.DataHealth == nil {
		return rpc.HealthVerdict{State: "ATTENTION", Reason: "Data health is unverified"}
	}
	if h.DataHealth.Summary.State != "current" && !h.DataHealth.ExpectedDelaysOnly() {
		reason := h.DataHealth.Summary.Label
		if len(h.DataHealth.Concerns) > 0 {
			reason = h.DataHealth.Concerns[0].Label + " · " + reason
		}
		return rpc.HealthVerdict{State: "ATTENTION", Reason: reason}
	}
	return rpc.HealthVerdict{State: "READY", Reason: h.DataHealth.Summary.Label}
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

func (s *Server) calendarDataHealth(now time.Time) []rpc.DataSourceHealth {
	var rows []rpc.DataSourceHealth
	for _, market := range []string{"us", "us-options", "de", "uk", "jp", "hk"} {
		row := rpc.UnknownDataSource("calendar:"+market, market+" sessions", "Official exchange calendar", "calendar", "Session timing")
		raw, _ := json.Marshal(rpc.MarketCalendarParams{Market: market, At: now, Days: 7})
		result, err := s.handleMarketCalendar(&rpc.Request{Params: raw})
		row.CheckedAt = now
		if err == nil {
			row.Name = result.Label + " sessions"
			row.Detail = "Embedded official calendar · coverage " + result.CoverageStart + " to " + result.CoverageEnd
			row.State, row.Receiving = "current", "Covered sessions"
			for _, session := range result.Sessions {
				if session.State == "unknown" {
					row.State, row.Receiving = "unknown", "Session coverage unverified"
				}
			}
		}
		row.Action = "Calendar coverage is maintained in Canary"
		rows = append(rows, row)
	}
	return rows
}
