// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// regimeSource is one regime indicator as the data-health page reads it:
// its provider, and what the current publication says about it.
type regimeSource struct {
	id, name, provider string
	meta               rpc.RegimeIndicatorMeta
	status             string
	cadence            string
	gammaQuality       *rpc.GammaSignalQuality
	// pending is set when the row is overdue only because its official
	// publisher has not yet released the close its schedule requires.
	pending *regimecore.PublicationPending
}

// regimeSources lists the indicators in the publication's order.
func regimeSources() []regimeSource {
	return []regimeSource{
		{id: "vix_term", name: "Volatility term-structure data", provider: "IBKR"}, {id: "vvix", name: "Volatility-of-volatility daily series", provider: "Cboe"},
		{id: "hyg_spy", name: "Credit/equity comparison data", provider: "IBKR"}, {id: "credit", name: "Credit spreads", provider: "FRED"},
		{id: "funding", name: "Funding rates", provider: "Federal Reserve / New York Fed"}, {id: "fx", name: "Foreign-exchange data", provider: "IBKR"},
		{id: "gamma", name: "Option prices, Greeks and open interest", provider: "IBKR · Canary gamma"}, {id: "breadth", name: "S&P 500 membership and breadth", provider: "Canary breadth"},
	}
}

// RegimeRows is the publication's row and one row for each of its
// indicators.
func RegimeRows(snapshots *regimecore.SnapshotCache, series *regimecore.SeriesCache, now time.Time) []rpc.DataSourceHealth {
	sources := regimeSources()
	publication, publicationCurrent := publicationRow(snapshots, now, sources)
	rows := []rpc.DataSourceHealth{publication}
	for _, source := range sources {
		rows = append(rows, regimeRow(series, source, publicationCurrent, now))
	}
	return rows
}

// publicationRow reads the current regime publication into the
// sources and returns its own row, and whether it is fresh. Without a
// publication the sources stay as they are and the row unknown.
func publicationRow(snapshots *regimecore.SnapshotCache, now time.Time, sources []regimeSource) (rpc.DataSourceHealth, bool) {
	publication := rpc.UnknownDataSource("regime_publication", "Regime publication", "Canary", "analytics_publication", "Regime assessment")
	publicationCurrent := false
	if snapshots == nil {
		return publication, false
	}
	view, err := snapshots.Current()
	if err != nil || view.Snapshot == nil {
		return publication, false
	}
	publication.CheckedAt = now
	publication.ValidUntil = now.Add(ObservationValidity)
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

// regimeRow is one indicator's row: its freshness by its own
// schedule, then its availability, then what holds it back.
func regimeRow(series *regimecore.SeriesCache, source regimeSource, publicationCurrent bool, now time.Time) rpc.DataSourceHealth {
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
	applyRegimeSeriesRefusal(series, &row, source.id, now)
	return row
}

// applyRegimeFreshness grades the row by the indicator's freshness, the
// schedule read now overriding the class it was published with.
func applyRegimeFreshness(row *rpc.DataSourceHealth, source regimeSource, now time.Time) {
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
		// not-due snapshot is next attempted at the next open. The time
		// belongs on this row only: RegimeFreshness.NextDueAt is when the
		// reading expires, a publication window after that open.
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
func applyRegimeSeriesRefusal(series *regimecore.SeriesCache, row *rpc.DataSourceHealth, id string, now time.Time) {
	switch id {
	case "vix_term":
		// Cboe's close is read and served only once VIX3M stops
		// disseminating; in session the row runs on the gateway's ticks
		// and a refusal of the close says nothing about them.
		if !regimecore.VIX3MDisseminating(marketcal.NYTime(now)) {
			series.ApplyRefusal(row, now, "CBOE_VIX3M")
		}
	case "vvix":
		series.ApplyRefusal(row, now, "CBOE_VVIX")
	case "credit":
		series.ApplyRefusal(row, now, regimecore.FREDSeriesHYOAS, regimecore.FREDSeriesIGOAS)
	case "funding":
		series.ApplyRefusal(row, now, regimecore.FREDSeriesCP3M, regimecore.FREDSeriesTBill3M)
	}
}
