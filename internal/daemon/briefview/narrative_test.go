// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefview

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestBriefNarrativeMarksOnlyAccountMoneySensitive(t *testing.T) {
	amount := 12345.67
	review := briefNarrativeReview(rpc.BriefReviewSection{
		SessionPnL: rpc.BriefAccountRow{BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK}, DailyPnLBase: &amount, EquityBase: &amount, BaseCurrency: "USD"},
	}, rpc.BriefSessionRow{})
	ready := briefNarrativeReady(rpc.BriefReadySection{
		Capital:       rpc.BriefCapitalRow{BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK}, Tier: "normal", DrawdownBase: &amount, AdjustedPeakBase: &amount, BaseCurrency: "USD"},
		PremiumAtRisk: rpc.BriefMoneyCoverageRow{BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK}, AmountBase: &amount, BaseCurrency: "USD"},
		HedgeCost:     rpc.BriefMoneyCoverageRow{BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK}, AmountBase: &amount, BaseCurrency: "USD"},
	})

	p := &briefProse{}
	p.figure("42.5%")
	var sensitive, publicFigures int
	for _, paragraph := range append(append(review, ready...), p.done()...) {
		for _, run := range paragraph.Runs {
			if run.AccountSensitive {
				sensitive++
				if run.Role != rpc.BriefRunRoleFigure {
					t.Fatalf("sensitive run role=%q text=%q", run.Role, run.Text)
				}
			} else if run.Role == rpc.BriefRunRoleFigure {
				publicFigures++
			}
		}
	}
	if sensitive < 5 || publicFigures == 0 {
		t.Fatalf("sensitive=%d public_figures=%d", sensitive, publicFigures)
	}
}

func TestBriefNarrativeWeavesInLastSessionWeekday(t *testing.T) {
	daily := 125.0
	review := rpc.BriefReviewSection{
		SessionPnL: rpc.BriefAccountRow{
			BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK},
			DailyPnLBase:  &daily,
			BaseCurrency:  "USD",
		},
		LastSession: rpc.BriefLastSessionRow{
			BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK},
			SessionDate:   "2026-08-14",
			DailyPnLBase:  &daily,
			BaseCurrency:  "USD",
			CapturedAt:    time.Date(2026, 8, 14, 20, 0, 0, 0, time.UTC),
		},
	}
	paragraphs := briefNarrativeReview(review, rpc.BriefSessionRow{
		Status: rpc.BriefStatusOK,
		IsOpen: false,
	})
	var text strings.Builder
	for _, paragraph := range paragraphs {
		for _, run := range paragraph.Runs {
			text.WriteString(run.Text)
		}
	}
	got := text.String()
	if !strings.Contains(got, "Friday closed with Daily P/L") || !strings.Contains(got, "Since Friday's close") {
		t.Fatalf("last session weekday missing from narrative: %q", got)
	}
	if strings.Contains(got, "2026-08-14") {
		t.Fatalf("raw session date duplicated in narrative: %q", got)
	}
}

func TestBriefNarrativeNamesPostLatchReportCheck(t *testing.T) {
	latchedAt := time.Date(2026, 8, 10, 6, 14, 0, 0, time.UTC)
	checkedAt := time.Date(2026, 8, 10, 14, 44, 0, 0, time.UTC)
	paragraphs := briefNarrativeReady(rpc.BriefReadySection{
		Latch: rpc.BriefLatchRow{
			BriefRowState:    rpc.BriefRowState{Status: rpc.BriefStatusAttention},
			Latched:          true,
			At:               latchedAt,
			ReportCoverageTo: latchedAt.Add(-72 * time.Hour),
			ReportCheckedAt:  checkedAt,
		},
	})
	var text strings.Builder
	for _, paragraph := range paragraphs {
		for _, run := range paragraph.Runs {
			text.WriteString(run.Text)
		}
	}
	got := text.String()
	if !strings.Contains(got, "Canary checked IBKR again") || !strings.Contains(got, "The newest daily report still covers through") {
		t.Fatalf("drawdown report status missing from narrative: %q", got)
	}
}

func TestBriefNarrativeUsesHumanMarketWords(t *testing.T) {
	got := briefRegimeReading(rpc.BriefRegimeRow{Stage: "early_warning", Verdict: "Stress signal present"})
	if got != "market conditions are in an early warning" {
		t.Fatalf("regime words = %q", got)
	}
	if strings.Contains(got, "_") || strings.Contains(got, "verdict") || strings.Contains(got, "stage") {
		t.Fatalf("technical regime vocabulary leaked into narrative: %q", got)
	}
}

func TestBriefNarrativeDoesNotAssignUnresolvedEarningsToOperator(t *testing.T) {
	res := &rpc.BriefResult{Ready: rpc.BriefReadySection{MarketEvents: []rpc.BriefMarketEventRow{{
		Status: rpc.BriefStatusAttention,
		Kind:   "earnings",
		Count:  1,
	}}}}
	for _, topic := range briefFlaggedTopics(briefTopics(res)) {
		if topic.label == "held-name earnings" {
			t.Fatal("unresolved earnings date was assigned to the operator")
		}
	}
}
