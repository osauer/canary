// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimequality

import (
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Of describes a regime reading, its zero-gamma result first.
func Of(r *rpc.RegimeSnapshotResult) []rpc.DataQualityHealth {
	if r == nil {
		return nil
	}
	out := []rpc.DataQualityHealth{}
	if q, ok := OfGamma(r.GammaZero.Envelope); ok {
		out = append(out, q)
	}
	out = append(out, OfClusters(r)...)
	return out
}

// OfClusters describes the reading's clusters and its authority.
func OfClusters(r *rpc.RegimeSnapshotResult) []rpc.DataQualityHealth {
	if r == nil {
		return nil
	}
	stale := staleRegimeClusters(r)
	partial := PartialClusters(r)
	authoritySummary := ""
	if health := r.AuthorityHealth; health != nil {
		switch health.Status {
		case rpc.RegimeAuthorityStale:
			stale = append(stale, "authority")
			authoritySummary = "authority: stale last-good"
		case rpc.RegimeAuthorityUnavailable:
			partial = append(partial, "authority")
			authoritySummary = "authority: unavailable"
		case rpc.RegimeAuthorityFresh:
			if health.FailureCode != rpc.RegimeAuthorityFailureNone {
				partial = append(partial, "authority")
				authoritySummary = "authority: latest operation failed"
			}
		default:
			partial = append(partial, "authority")
			authoritySummary = "authority: invalid health"
		}
		if authoritySummary != "" && health.FailureCode != rpc.RegimeAuthorityFailureNone {
			authoritySummary += " (" + string(health.FailureCode) + ")"
		}
	}
	if len(stale) == 0 && len(partial) == 0 {
		return nil
	}
	status := "stale"
	var summary []string
	if len(partial) > 0 {
		status = "partial"
		summary = append(summary, "partial: "+strings.Join(partial, ", "))
	}
	if len(stale) > 0 {
		summary = append(summary, "stale: "+strings.Join(stale, ", "))
	}
	if authoritySummary != "" {
		summary = append(summary, authoritySummary)
	}
	q := rpc.DataQualityHealth{
		Surface:         "regime",
		Status:          status,
		StaleClusters:   stale,
		PartialClusters: partial,
		AsOf:            r.AsOf,

		Summary: strings.Join(summary, "; ")}
	return []rpc.DataQualityHealth{q}
}

func staleRegimeClusters(r *rpc.RegimeSnapshotResult) []string {
	candidates := []struct {
		name string
		rows []regimeClusterQualityRow
	}{
		{name: "vol", rows: []regimeClusterQualityRow{
			{status: r.VIXTermStructure.Status, band: regimecore.BandForVIX(r.VIXTermStructure)},
			{status: r.VolOfVol.Status, band: regimecore.BandForVolOfVol(r.VolOfVol)},
		}},
		{name: "credit", rows: []regimeClusterQualityRow{
			{status: r.HYGSPYDivergence.Status, band: regimecore.BandForHYGSPY(r.HYGSPYDivergence)},
			{status: r.CreditSpreads.Status, band: regimecore.BandForCreditSpreads(r.CreditSpreads)},
		}},
		{name: "funding", rows: []regimeClusterQualityRow{{status: r.FundingStress.Status, band: regimecore.BandForFundingStress(r.FundingStress)}}},
		{name: "FX", rows: []regimeClusterQualityRow{{status: r.USDJPY.Status, band: regimecore.BandForUSDJPY(r.USDJPY)}}},
		{name: "gamma", rows: []regimeClusterQualityRow{{status: r.GammaZero.Status, band: regimecore.BandForGamma(r.GammaZero)}}},
		{name: "breadth", rows: []regimeClusterQualityRow{{status: r.Breadth.Status, band: regimecore.BandForBreadth(r.Breadth)}}},
	}
	out := []string{}
	for _, c := range candidates {
		if regimecore.ClusterScheduled(*r, c.name) {
			continue
		}
		if clusterEvidenceIsStale(c.rows) {
			out = append(out, c.name)
		}
	}
	return out
}

type regimeClusterQualityRow struct {
	status string
	band   string
}

func clusterEvidenceIsStale(rows []regimeClusterQualityRow) bool {
	stale := false
	for _, row := range rows {
		if row.status == rpc.RegimeStatusStale {
			stale = true
		}
	}
	return stale
}

// PartialClusters names the clusters whose inputs are unavailable or
// incomplete.
func PartialClusters(r *rpc.RegimeSnapshotResult) []string {
	volPartial := regimeRequiredFieldsMissing(r.VIXTermStructure.Status, r.VIXTermStructure.Band, r.VIXTermStructure.FieldsMissing)
	creditPartial := regimeRequiredFieldsMissing(r.HYGSPYDivergence.Status, r.HYGSPYDivergence.Band, r.HYGSPYDivergence.FieldsMissing) ||
		regimeRequiredFieldsMissing(r.CreditSpreads.Status, r.CreditSpreads.Band, r.CreditSpreads.FieldsMissing)
	candidates := []struct {
		name     string
		statuses []string
		partial  bool
	}{
		{name: "vol", statuses: []string{r.VIXTermStructure.Status, r.VolOfVol.Status}, partial: volPartial},
		{name: "credit", statuses: []string{r.HYGSPYDivergence.Status, r.CreditSpreads.Status}, partial: creditPartial},
		{name: "funding", statuses: []string{r.FundingStress.Status}, partial: regimeRequiredFieldsMissing(r.FundingStress.Status, r.FundingStress.Band, r.FundingStress.FieldsMissing)},
		{name: "FX", statuses: []string{r.USDJPY.Status}, partial: regimeRequiredFieldsMissing(r.USDJPY.Status, r.USDJPY.Band, r.USDJPY.FieldsMissing)},
		{name: "gamma", statuses: []string{r.GammaZero.Status}, partial: regimeRequiredFieldsMissing(r.GammaZero.Status, r.GammaZero.Band, r.GammaZero.FieldsMissing)},
		{name: "breadth", statuses: []string{r.Breadth.Status}, partial: regimeRequiredFieldsMissing(r.Breadth.Status, r.Breadth.Band, r.Breadth.FieldsMissing)},
	}
	out := []string{}
	for _, c := range candidates {
		if c.partial ||
			hasRegimeStatus(c.statuses, rpc.RegimeStatusComputing) ||
			hasRegimeStatus(c.statuses, rpc.RegimeStatusUnavailable) ||
			hasRegimeStatus(c.statuses, rpc.RegimeStatusError) {
			out = append(out, c.name)
		}
	}
	return out
}

func regimeRequiredFieldsMissing(status string, band string, fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case rpc.RegimeStatusOK, rpc.RegimeStatusStale:
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(band)) {
	case "", "unranked":
		return true
	default:
		return false
	}
}

func hasRegimeStatus(statuses []string, want string) bool {
	for _, status := range statuses {
		if strings.EqualFold(strings.TrimSpace(status), want) {
			return true
		}
	}
	return false
}
