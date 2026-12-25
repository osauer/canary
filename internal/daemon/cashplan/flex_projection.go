// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

var flexCashProjectionCoverageGaps = []string{
	"unsettled debit obligations already outstanding at the statement baseline",
	"complete account-wide intraday executions, including manual and offline trades",
	"intraday withdrawals, transfers, FX cash legs, corporate actions and other cash movements",
	"exact fees and uninterrupted activity coverage since the baseline",
}

// FlexProjection computes diagnostic estimates only. In particular,
// neither a balanced statement nor an empty local journal proves the absence
// of hidden offsetting credits/debits or obligations predating the statement.
func FlexProjection(baseline FlexBaseline, baselineErr error, scope stateio.BrokerScope, ccy string, current LedgerRow, known Settlement, commitments Commitments, reserve float64) *rpc.CashSweepSettlementProjection {
	out := &rpc.CashSweepSettlementProjection{State: "unavailable", Source: "flex_projection", CoverageGaps: slices.Clone(flexCashProjectionCoverageGaps)}
	if baselineErr != nil {
		out.Reason = baselineErr.Error()
		return out
	}
	row, exists := baseline.Currencies[ccy]
	if !baseline.Scope.Same(scope) || !exists || row.EndingCash == nil || row.EndingSettledCash == nil ||
		!finite(*row.EndingCash) || !finite(*row.EndingSettledCash) ||
		baseline.ReportFingerprint == "" || baseline.QueryFingerprint == "" || baseline.ToDate.IsZero() || baseline.ActivityFrom.IsZero() {
		out.Reason = "Flex cash baseline has no exact current-account native-currency row"
		return out
	}
	out.State = "held"
	out.Reason = "Flex baseline found; sweep held until baseline obligations and complete intraday cash activity are verified"
	out.QueryFingerprint, out.ReportFingerprint = baseline.QueryFingerprint, baseline.ReportFingerprint
	out.StatementDate, out.AcceptedAt, out.ActivityFrom = baseline.ToDate.Format(time.DateOnly), baseline.AcceptedAt, baseline.ActivityFrom
	out.GeneratedLabel = baseline.GeneratedAt.Format("20060102;150405")
	out.BaselineCash, out.BaselineSettledCash = new(*row.EndingCash), new(*row.EndingSettledCash)
	if !known.Known || unknownReason(known.Known, known.Reason, known.Unknown, ccy) != "" {
		out.Reason += "; known purchase deductions are unavailable"
		return out
	}
	purchases, sales := known.PurchaseCosts[ccy], known.SaleProceeds[ccy]
	if purchases < 0 || sales < 0 || !finite(purchases) || !finite(sales) {
		out.Reason += "; known purchase or sale totals are invalid"
		return out
	}
	out.KnownPurchases, out.KnownExcludedSales = new(purchases), new(sales)
	if !current.Observed || !finite(current.TradeDate) {
		return out
	}
	// Excluding observed sales from the live-cash ceiling also catches known
	// sale credits offsetting a cash withdrawal. Same-report-day credits may
	// be excluded twice; that caution still does not prove unseen activity.
	cash := min(current.TradeDate-sales, *row.EndingSettledCash-purchases)
	if !finite(cash) {
		return out
	}
	out.EstimatedCash = new(max(0, cash))
	// Sale proceeds are never added to the baseline. A later confirmed Flex
	// baseline is the only credit; neither journal principal nor fees are
	// certified account-wide evidence.
	if unknownReason(commitments.Known, commitments.Reason, commitments.Unknown, ccy) != "" {
		return out
	}
	committed := commitments.ByCurrency[ccy]
	if committed < 0 || reserve < 0 || !finite(committed) || !finite(reserve) {
		return out
	}
	free := cash - committed - reserve
	if !finite(free) {
		return out
	}
	out.EstimatedFree = new(max(0, free))
	return out
}

func flexCashProjectionEvidence(p *rpc.CashSweepSettlementProjection) []string {
	if p == nil {
		return nil
	}
	out := []string{p.Reason}
	if p.StatementDate != "" {
		out = append(out, fmt.Sprintf("Flex statement %s; estimates are unverified and cannot authorise a sweep", p.StatementDate))
	}
	return out
}

// FlexBaseline is historical broker statement evidence, not proof of
// intraday cash or absence of unsettled debits. Mode is bound to the caller's
// concrete current broker scope; Flex does not assert a paper/live mode.
type FlexBaseline struct {
	QueryFingerprint, ReportFingerprint string
	Scope                               stateio.BrokerScope
	FromDate, ToDate, ReportDate        time.Time
	// GeneratedAt retains the parser's timezone-less generation ordering label.
	// It must never be used as an actual UTC event cutoff.
	GeneratedAt time.Time
	// AcceptedAt is the latest local inventory acceptance, refreshed on ingestion.
	// It is neither the original network receipt nor broker generation time.
	AcceptedAt time.Time
	// ActivityFrom deliberately includes the complete reporting day. No exact
	// statement cutoff is documented, so even same-day buys may be overreserved.
	ActivityFrom time.Time
	Currencies   map[string]FlexBaselineCurrency
}

type FlexBaselineCurrency struct{ EndingCash, EndingSettledCash *float64 }
