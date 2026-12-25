// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCostTotalsKeepHistoricalCurrenciesSeparate(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		records := testRecords()[1:3]
		records[0].BaseCurrency, records[0].FXRate = "EUR", new(0.9)
		records[1].BaseCurrency, records[1].FXRate = "USD", new(1.0)
		if reverse {
			records[0], records[1] = records[1], records[0]
		}
		got := Costs(records, "", "paper", 15, Poll[*session]{}, false, testAt)
		if err := rpc.ValidateReportingCostsResult(got); err != nil {
			t.Fatal(err)
		}
		totals := got.ByMonth[0]
		if got.BaseCurrency != "" || totals.HalfSpreadBase != nil || len(totals.ByCurrency) != 2 || totals.ByCurrency[0].Currency != "EUR" || !closeTo(totals.ByCurrency[0].HalfSpreadBase, 9) || totals.ByCurrency[1].Currency != "USD" || !closeTo(totals.ByCurrency[1].HalfSpreadBase, 10) {
			t.Fatalf("mixed units: %+v", got)
		}
	}
}

func TestCostMeasurementRequiresExplicitLiveFeed(t *testing.T) {
	for _, feed := range []string{rpc.MarketDataLive, rpc.MarketDataDelayed, rpc.MarketDataFrozen, rpc.MarketDataDelayedFrozen, "", "unexpected"} {
		rec := testRecords()[1]
		rec.Quote.DataType = feed
		got := CostOf(rec)
		if feed == rpc.MarketDataLive {
			if got.Status != rpc.CostFillMeasured {
				t.Fatal(got)
			}
		} else if got.Status != rpc.CostFillUnknown || got.HalfSpread != nil || got.HalfSpreadBase != nil || got.Reason == "" {
			t.Fatalf("%s: %+v", feed, got)
		}
	}
	rec := testRecords()[1]
	rec.BaseCurrency = ""
	got := CostOf(rec)
	if got.HalfSpreadBase != nil || got.FXRate != nil {
		t.Fatal("currency-free conversion", got)
	}
}

func TestBuildReportingCostsMeasuresHalfSpreadAndTotals(t *testing.T) {
	t.Parallel()
	records := testRecords()
	poll := Poll[*session]{At: testAt, Complete: true, Executions: 3}
	result := Costs(records, "", "paper", 15, poll, true, testAt)
	if err := rpc.ValidateReportingCostsResult(result); err != nil {
		t.Fatal(err)
	}
	if len(result.Fills) != 4 || result.Fills[0].ExecID != "e1" || result.Fills[3].ExecID != "e4" {
		t.Fatalf("fills = %+v, want ascending by execution time", result.Fills)
	}
	// Records arrive unsorted; the report orders them.
	option, stock, unknown, noMultiplier := result.Fills[0], result.Fills[1], result.Fills[2], result.Fills[3]
	if option.Status != rpc.CostFillMeasured || !closeTo(*option.HalfSpread, 10) || !closeTo(*option.HalfSpreadBase, 9) || option.Class != rpc.CostClassOption || option.Multiplier != 100 {
		t.Fatalf("option fill = %+v, want (1.30-1.25)*2*100 = 10 USD, 9 EUR", option)
	}
	if stock.Status != rpc.CostFillMeasured || !closeTo(*stock.HalfSpread, 10) || !closeTo(*stock.HalfSpreadBase, 9) || stock.Class != rpc.CostClassStock {
		t.Fatalf("stock fill = %+v, want (10.40-10.50)*-1*100 = 10 USD", stock)
	}
	if unknown.Status != rpc.CostFillUnknown || unknown.Reason != "timeout" || unknown.HalfSpread != nil {
		t.Fatalf("unknown fill = %+v", unknown)
	}
	if noMultiplier.Status != rpc.CostFillUnknown || noMultiplier.Reason != "multiplier_unknown" || noMultiplier.Quote.Status != rpc.FillQuoteQuoted {
		t.Fatalf("option without multiplier = %+v", noMultiplier)
	}
	if result.Coverage.Fills != 4 || result.Coverage.Quoted != 3 || result.Coverage.Unknown != 1 || *result.Coverage.Ratio != 0.75 {
		t.Fatalf("coverage = %+v", result.Coverage)
	}
	if result.BaseCurrency != "EUR" || result.Mode != "paper" {
		t.Fatalf("base %q mode %q", result.BaseCurrency, result.Mode)
	}
	if len(result.ByMonth) != 2 || result.ByMonth[0].Key != "2026-09" || result.ByMonth[0].Fills != 3 || result.ByMonth[0].Measured != 2 || !closeTo(*result.ByMonth[0].HalfSpreadBase, 18) || result.ByMonth[1].Key != "2026-10" || result.ByMonth[1].HalfSpreadBase != nil {
		t.Fatalf("by month = %+v", result.ByMonth)
	}
	if len(result.BySource) != 2 || result.BySource[0].Key != rpc.FillQuoteSourceBroker || result.BySource[0].Measured != 0 || result.BySource[1].Key != rpc.FillQuoteSourceCanary || !closeTo(*result.BySource[1].HalfSpreadBase, 18) {
		t.Fatalf("by source = %+v", result.BySource)
	}
	if len(result.ByClass) != 2 || result.ByClass[0].Key != rpc.CostClassOption || result.ByClass[0].Fills != 2 || !closeTo(*result.ByClass[0].HalfSpreadBase, 9) || result.ByClass[1].Key != rpc.CostClassStock {
		t.Fatalf("by class = %+v", result.ByClass)
	}
	if result.Observation.Visibility != rpc.ExecutionVisibilityUnproven || result.Observation.Action == "" || result.Observation.IntervalSeconds != 60 || !result.Observation.LastPollComplete {
		t.Fatalf("observation = %+v", result.Observation)
	}

	filtered := Costs(records, "2026-10", "paper", 15, Poll[*session]{OtherClientsSeen: true}, true, testAt)
	if err := rpc.ValidateReportingCostsResult(filtered); err != nil {
		t.Fatal(err)
	}
	if len(filtered.Fills) != 1 || filtered.Fills[0].ExecID != "e4" || filtered.Coverage.Fills != 1 || len(filtered.ByMonth) != 1 {
		t.Fatalf("month filter = %+v", filtered.Fills)
	}
	if filtered.Observation.Visibility != rpc.ExecutionVisibilityAllClients || filtered.Observation.Action != "" {
		t.Fatalf("observation after another client's fill = %+v", filtered.Observation)
	}

	empty := Costs(nil, "", "paper", 15, Poll[*session]{}, false, testAt)
	if err := rpc.ValidateReportingCostsResult(empty); err != nil {
		t.Fatal(err)
	}
	if empty.Coverage.Ratio != nil || empty.Observation.Polling {
		t.Fatalf("empty report = %+v", empty)
	}
}
