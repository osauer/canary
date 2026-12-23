// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestBuildCompositeAndSummaryBaseline(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 10, 15, 0, 0, 0, time.UTC)
	r := &rpc.RegimeSnapshotResult{
		AsOf:             now,
		VIXTermStructure: rpc.RegimeVIXTerm{Status: rpc.RegimeStatusOK, Ratio: new(0.85), VIX: new(14.0), VIX3M: new(16.5)},
		FundingStress:    rpc.RegimeFundingStress{Status: rpc.RegimeStatusOK, SpreadBps: new(12.0)},
		USDJPY:           rpc.RegimeUSDJPY{Status: rpc.RegimeStatusOK, Last: new(150.0), WeeklyChange: new(0.2)},
		Breadth:          rpc.RegimeBreadth{Status: rpc.RegimeStatusOK, PctAbove50DMA: 68.0},
	}
	AnnotateMetadata(r, nil)
	comp := BuildComposite(r)
	if comp.RankedCount != 3 || comp.GreenCount != 3 {
		t.Fatalf("unexpected composite: %+v", comp)
	}
	summary := BuildSummary(r)
	if summary.PunchLine == "" {
		t.Fatalf("empty punch line in summary: %+v", summary)
	}
}
