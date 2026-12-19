// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
)

func TestRenderEdgeLevelsNamesEveryVersionAndWhatIsPending(t *testing.T) {
	means := func() []rpc.EdgeLevelsResultMean {
		var out []rpc.EdgeLevelsResultMean
		for _, v := range rpc.EdgeLevelsVersions {
			out = append(out, rpc.EdgeLevelsResultMean{Version: v, CloseMeanPct: -1.25, CloseDays: 4, CloseBeatsHeld: 1})
		}
		return out
	}
	look := rpc.EdgeLevelsLook{LookMinutes: 60, Split: "2026-05-01", Sample: rpc.EdgeLevelsSample{StockDays: 4, Sessions: 4, Names: 1, Rows: map[string]int{rpc.EdgeLevelsRowLosing: 4}, Excluded: map[string]int{"first_hour_incomplete": 1}},
		Counts: []rpc.EdgeLevelsTally{{Reading: rpc.EdgeLevelsReadingPriorLow, Half: rpc.EdgeLevelsHalfAll, Days: 4, Cuts: 2}},
		Days:   []rpc.EdgeLevelsDay{{Symbol: "TESTA", Session: "2026-03-02", Contracts: 2, Row: rpc.EdgeLevelsRowLosing, Look: rpc.EdgeLevelsDraft{Results: []rpc.EdgeLevelsDayResult{{Version: rpc.EdgeLevelsVersionHeld, ClosePct: 1.5}}}}}}
	for _, half := range []string{rpc.EdgeLevelsHalfAll, rpc.EdgeLevelsHalfFirst, rpc.EdgeLevelsHalfSecond} {
		look.Summary = append(look.Summary, rpc.EdgeLevelsSum{Reading: rpc.EdgeLevelsReadingPriorLow, Row: rpc.EdgeLevelsRowLosing, Half: half, Size: rpc.EdgeLevelsSizeHalves, StockDays: 4, Results: means()})
	}
	// The calls' figure over 25 days, one of which moved -94,637 of the
	// -133,079: the line names that day and the figure without it.
	cell := rpc.EdgeLevelsMoneyCell{Days: 25, Pct: -4.2, Money: -133079, Weight: 3168500, LargestDayShare: 0.13, LargestDayMoney: -94637, PctWithoutLargestDay: new(-1.31)}
	look.Insurance = []rpc.EdgeLevelsInsurance{{Reading: rpc.EdgeLevelsReadingPriorLow, Size: rpc.EdgeLevelsSizeHalves, Half: rpc.EdgeLevelsHalfAll, Version: rpc.EdgeLevelsVersionRule, Basis: rpc.EdgeLevelsBasisOption, Days: 25, Cuts: 25,
		Money: &rpc.EdgeLevelsInsuranceMoney{TurnedClose: cell, KeptClose: rpc.EdgeLevelsMoneyCell{Days: 3, Pct: 2, LargestDayShare: 0.5}, AllClose: rpc.EdgeLevelsMoneyCell{Days: 1, Pct: -5, Money: -5, Weight: 100, LargestDayShare: 1, LargestDayMoney: -5}}}}
	r := rpc.EdgeLevelsResult{SchemaVersion: rpc.EdgeLevelsSchemaVersion, State: rpc.EdgeStateCurrent, NotExecution: true, From: "2026-03-02", To: "2026-06-30", Pending: 2, Incomplete: true, Looks: []rpc.EdgeLevelsLook{look}}
	var out bytes.Buffer
	renderEdgeLevels(&Env{Stdout: &out}, r, true)
	text := out.String()
	for _, want := range []string{"2 stock-days are still being read", "Look 60 minutes after the open", "Under the prior low at the look", "Held", "Reduced at once", "The rule", "With its buy back", "Cut with the index", "1/4", "Cuts 2", "first hour incomplete 1", "TESTA", "modelled", "no spread or fee",
		"-4.2% (25 days; one day -94,637 of it, -1.3% without that day; largest position 13% of the calls' value)", "-5.0% (1 day, -5)", "no days",
		"+2.0% (3 days; largest position 50% of the calls' value)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output lacks %q:\n%s", want, text)
		}
	}
}
