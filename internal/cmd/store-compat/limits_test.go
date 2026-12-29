// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const testLimits = `
# a comment line
2 registry   # one per close and one for the feed
1 sent (event)  # the journal closes its hour
report prices # follows the clock
`

func TestQuietLimitsHoldEveryRunOfTheCandidate(t *testing.T) {
	limits, err := parseQuietLimits(testLimits)
	if err != nil {
		t.Fatal(err)
	}
	full := map[string]int64{"registry": 2, "sent (event)": 1}
	for _, tc := range []struct {
		name   string
		runs   []map[string]int64
		breach string // the one breach expected, by its start; empty for none
		hint   string
	}{
		{name: "equal passes", runs: []map[string]int64{full, full, full}},
		{name: "one of three runs over the limit fails", runs: []map[string]int64{full, {"registry": 3, "sent (event)": 1}, full},
			breach: "registry: limit 2, saved 2, 3, 2 times"},
		{name: "an unlisted type may save nothing", runs: []map[string]int64{full, full, {"registry": 2, "sent (event)": 1, "new": 1}},
			breach: "new: limit 0, saved 0, 0, 1 times"},
		{name: "below in every run is a hint", runs: []map[string]int64{{"registry": 1, "sent (event)": 1}, {"registry": 1}, {}},
			hint: "registry: limit 2, saved 1, 1, 0 times in the runs: the limit can be lowered to 1"},
		{name: "a reported type stops nothing", runs: []map[string]int64{{"registry": 2, "sent (event)": 1, "prices": 90}},
			hint: "prices: saved 90 times"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			breaches, _, hints, err := limits.judge(tc.runs, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(breaches, "\n"); (tc.breach == "") != (got == "") || len(breaches) > 1 || !strings.HasPrefix(got, tc.breach) {
				t.Errorf("breaches %q, want %q", breaches, tc.breach)
			}
			if tc.hint != "" && !strings.Contains(strings.Join(hints, "\n"), tc.hint) {
				t.Errorf("hints %q, want %q", hints, tc.hint)
			}
			meters := make([]workMeters, len(tc.runs))
			for i, run := range tc.runs {
				meters[i].quiet, meters[i].chartReads = run, 1
			}
			err = checkQuiet(limits, nil, meters)
			if (err != nil) != (tc.breach != "") {
				t.Errorf("checkQuiet = %v, want an error only on a breach", err)
			}
			if err != nil && (!strings.Contains(err.Error(), tc.breach) || !strings.Contains(err.Error(), "with the reason in the same commit")) {
				t.Errorf("the failure %q does not name the breach and how to clear it", err)
			}
		})
	}
}

// The previous release runs beside the candidate in the same minutes. A breach
// it shows as well does not stop the release; one it does not show does.
func TestQuietBreachThePreviousReleaseSharesOnlyReports(t *testing.T) {
	limits, err := parseQuietLimits("2 registry # why\n1 sent (event) # why")
	if err != nil {
		t.Fatal(err)
	}
	saved := func(name string, counts ...int64) []workMeters {
		runs := make([]workMeters, len(counts))
		for i, n := range counts {
			runs[i] = workMeters{quiet: map[string]int64{"registry": 2, "sent (event)": 1}, chartReads: 1}
			runs[i].quiet[name] = n
		}
		return runs
	}
	noCounts := saved("registry", 5, 5, 5)
	noCounts[1].quiet = nil
	for _, tc := range []struct {
		name                string
		previous, candidate []workMeters
		breach, report      string // the start of the one line expected
	}{
		{name: "over the limit, previous at it", previous: saved("registry", 2, 2, 2), candidate: saved("registry", 2, 3, 2),
			breach: "registry: limit 2, saved 2, 3, 2 times in the runs, by the previous release 2, 2, 2 times"},
		{name: "both over by the same", previous: saved("registry", 3, 3, 3), candidate: saved("registry", 3, 3, 3),
			report: "registry: limit 2, saved 3, 3, 3 times in the runs, by the previous release 3, 3, 3 times"},
		{name: "the highest run decides", previous: saved("registry", 2, 3, 2), candidate: saved("registry", 3, 3, 3),
			report: "registry: limit 2, saved 3, 3, 3 times in the runs, by the previous release 2, 3, 2 times"},
		{name: "over a previous that is over too", previous: saved("registry", 3, 3, 3), candidate: saved("registry", 3, 4, 3),
			breach: "registry: limit 2, saved 3, 4, 3 times in the runs, by the previous release 3, 3, 3 times"},
		{name: "unlisted, saved by both", previous: saved("new", 1, 1, 1), candidate: saved("new", 1, 1, 1),
			report: "new: limit 0, saved 1, 1, 1 times in the runs, by the previous release 1, 1, 1 times"},
		{name: "unlisted, saved by the candidate only", previous: saved("new", 0, 0, 0), candidate: saved("new", 0, 0, 1),
			breach: "new: limit 0, saved 0, 0, 1 times in the runs, by the previous release 0, 0, 0 times"},
		{name: "a previous run without counts excuses nothing", previous: noCounts, candidate: saved("registry", 3, 3, 3),
			breach: "registry: limit 2, saved 3, 3, 3 times in the runs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			breaches, shared, _, err := limits.judge(quietRuns(tc.candidate), quietRuns(tc.previous))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct {
				what, start string
				got         []string
			}{{"breach", tc.breach, breaches}, {"report", tc.report, shared}} {
				if want.start == "" && len(want.got) == 0 {
					continue
				}
				if want.start == "" || len(want.got) != 1 || !strings.HasPrefix(want.got[0], want.start) {
					t.Errorf("%s lines %q, want one that starts with %q", want.what, want.got, want.start)
				}
			}
			if err := checkQuiet(limits, tc.previous, tc.candidate); (err != nil) != (tc.breach != "") {
				t.Errorf("checkQuiet = %v, want an error only on a breach", err)
			}
		})
	}
}

// A run without counts is a check that did not happen, never a quiet one.
func TestQuietLimitsNeedTheCandidatesCounts(t *testing.T) {
	limits, err := parseQuietLimits(testLimits)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkQuiet(limits, nil, []workMeters{{quiet: map[string]int64{}, chartReads: 1}, {chartReads: 1}}); err == nil {
		t.Error("a run without counts passed")
	}
	if err := checkQuiet(limits, nil, nil); err == nil {
		t.Error("no run at all passed")
	}
	// No save of a chart nobody read shows nothing.
	if err := checkQuiet(limits, nil, []workMeters{{quiet: map[string]int64{}, chartReads: 1}, {quiet: map[string]int64{}}}); err == nil || !strings.Contains(err.Error(), "no read of the followed chart") {
		t.Errorf("a run that never read the followed chart: %v", err)
	}
}

// Only the stock's five-minute bars count, and only inside the stretch.
func TestChartReadsAreCountedInTheQuietStretch(t *testing.T) {
	frames := `{"At":"2026-06-08T14:00:00Z","Name":"reqHistoricalData","Fields":["1","0","SYNH","STK","5 mins","6 D"]}
{"At":"2026-06-08T14:05:00Z","Name":"reqHistoricalData","Fields":["2","0","SYNH","STK","5 mins","4 D"]}
{"At":"2026-06-08T14:05:01Z","Name":"reqHistoricalData","Fields":["3","0","SYNH","STK","1 day","4 D"]}
{"At":"2026-06-08T14:05:02Z","Name":"reqHistoricalData","Fields":["4","0","MES","FUT","5 mins","4 D"]}
{"At":"2026-06-08T14:05:03Z","Name":"reqMktData","Fields":["5","0","SYNH"]}
{"At":"2026-06-08T14:10:00Z","Name":"reqHistoricalData","Fields":["6","0","SYNH","STK","5 mins","4 D"]}
`
	from := time.Date(2026, 6, 8, 14, 3, 0, 0, time.UTC)
	if n, err := countChartReads(strings.NewReader(frames), from, from.Add(3*time.Minute)); err != nil || n != 1 {
		t.Errorf("counted %d reads, %v; want 1", n, err)
	}
	if _, err := countChartReads(strings.NewReader(frames+"{"), from, from.Add(3*time.Minute)); err == nil {
		t.Error("a cut record passed")
	}
}

func TestQuietLimitsFileFailsLoudly(t *testing.T) {
	if _, err := parseQuietLimits(quietLimitsFile); err != nil {
		t.Errorf("the checked-in file: %v", err)
	}
	for name, line := range map[string]string{
		"no number":         "registry # why",
		"a word":            "many registry # why",
		"zero":              "0 registry # why",
		"below zero":        "-1 registry # why",
		"no type":           "3 # why",
		"no reason":         "3 registry",
		"an empty reason":   "3 registry #  ",
		"listed twice":      "3 registry # why\n4 registry # why",
		"listed two ways":   "report registry # why\n4 registry # why",
		"a fractional save": "1.5 registry # why",
	} {
		if _, err := parseQuietLimits("1 other # why\n" + line); err == nil || !strings.Contains(err.Error(), "quiet-limits.txt line") {
			t.Errorf("%s: %q gave %v, want an error naming the line", name, line, err)
		}
	}
}

// The quiet stretch is the difference of two readings of the daemon's list.
func TestQuietWorkIsTheDifferenceOfTwoReadings(t *testing.T) {
	before := map[string]int64{"registry": 5, "still": 3}
	after := map[string]int64{"registry": 7, "still": 3, "new": 1}
	got := quietWork(before, after)
	if len(got) != 2 || got["registry"] != 2 || got["new"] != 1 {
		t.Errorf("quietWork = %v", got)
	}
	if quietWork(nil, after) != nil || quietWork(before, nil) != nil {
		t.Error("a missing reading gave counts")
	}
	for want, typ := range map[string]rpc.WorkType{
		"registry":         {Source: rpc.WorkSourceDocument, Name: "registry"},
		"sent (event)":     {Source: rpc.WorkSourceEvent, Name: "sent"},
		"bars (record)":    {Source: rpc.WorkSourceObservation, Name: "bars"},
		"fees (statement)": {Source: rpc.WorkSourceStatement, Name: "fees"},
	} {
		if got := workTypeName(typ); got != want {
			t.Errorf("workTypeName(%v) = %q, want %q", typ, got, want)
		}
	}
}
