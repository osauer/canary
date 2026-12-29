// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The comparison with the previous release cannot show waste that both
// builds share, so the candidate's quiet stretch is also held to a limit per
// stored type. With the markets closed, the price standing still and nobody
// asking there is almost nothing to save, and what there is should be known
// by name. quiet-limits.txt names it; a type it does not list may save
// nothing.
//
// The counts do not follow the hour of the run: every market's session is set
// before the daemon starts (workSessions), what the daemon derives from a
// session is measured from its open and close, and no date changes during a
// run (untilNewDay). So a breach is the
// candidate's, also when the previous release beside it saved as much: that
// is what undoing a fix made since that release looks like. The previous
// release's counts are named in the failure and excuse nothing.

//go:embed quiet-limits.txt
var quietLimitsFile string

// quietLimits is what each listed stored type may save in the quiet stretch.
// A type under reportOnly varies too much for a limit to stop a release.
type quietLimits struct {
	most       map[string]int64
	reportOnly map[string]bool
}

// parseQuietLimits reads one "LIMIT TYPE # REASON" line per stored type,
// where LIMIT is a whole number above zero or the word report. A line it
// does not understand is an error: a limit nobody applies looks like one
// that holds.
func parseQuietLimits(text string) (quietLimits, error) {
	limits := quietLimits{most: map[string]int64{}, reportOnly: map[string]bool{}}
	number := 0
	for line := range strings.SplitSeq(text, "\n") {
		number++
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		bad := func(why string) (quietLimits, error) {
			return quietLimits{}, fmt.Errorf("quiet-limits.txt line %d: %s: %q", number, why, line)
		}
		entry, reason, _ := strings.Cut(line, "#")
		limit, name, _ := strings.Cut(strings.TrimSpace(entry), " ")
		name = strings.TrimSpace(name)
		_, listed := limits.most[name]
		switch {
		case name == "":
			return bad("want LIMIT TYPE # REASON")
		case strings.TrimSpace(reason) == "":
			return bad("the reason is missing")
		case listed || limits.reportOnly[name]:
			return bad("the type is listed twice")
		}
		if limit == "report" {
			limits.reportOnly[name] = true
			continue
		}
		most, err := strconv.ParseInt(limit, 10, 64)
		if err != nil || most < 1 {
			return bad("the limit is a whole number above zero, or report; a type that may save nothing is not listed")
		}
		limits.most[name] = most
	}
	return limits, nil
}

// judge holds every run's quiet stretch to the limits. One run above a limit
// is a breach; its line also names what the previous release's runs saved. A
// hint names a limit no run reached.
func (l quietLimits) judge(runs, previous []map[string]int64) (breaches, hints []string, err error) {
	names := map[string]bool{}
	for _, run := range runs {
		if run == nil {
			return nil, nil, errors.New("the candidate's work list gave no counts for the quiet stretch, so its limits cannot be judged")
		}
		for name := range run {
			names[name] = true
		}
	}
	if len(runs) == 0 {
		return nil, nil, errors.New("no run of the candidate to judge")
	}
	for name := range l.most {
		names[name] = true
	}
	for name := range l.reportOnly {
		names[name] = true
	}
	// A build without a work list gives no counts.
	counted := len(previous) > 0 && !slices.ContainsFunc(previous, func(run map[string]int64) bool { return run == nil })
	for _, name := range slices.Sorted(maps.Keys(names)) {
		most, seen := highest(runs, name)
		switch limit := l.most[name]; {
		case l.reportOnly[name]:
			hints = append(hints, fmt.Sprintf("%s: saved %s times in the runs (reported only, no limit)", name, seen))
		case most > limit:
			line := fmt.Sprintf("%s: limit %d, saved %s times in the runs", name, limit, seen)
			if counted {
				_, before := highest(previous, name)
				line += fmt.Sprintf(", by the previous release %s times", before)
			}
			breaches = append(breaches, line)
		case most < limit:
			hints = append(hints, fmt.Sprintf("%s: limit %d, saved %s times in the runs: the limit can be lowered to %d unless its comment says the count varies", name, limit, seen, most))
		}
	}
	return breaches, hints, nil
}

// highest is the most any run saved of a type, and every run's count.
func highest(runs []map[string]int64, name string) (most int64, seen string) {
	counts := make([]string, len(runs))
	for i, run := range runs {
		most = max(most, run[name])
		counts[i] = strconv.FormatInt(run[name], 10)
	}
	return most, strings.Join(counts, ", ")
}

// checkQuiet prints what the limits say about the candidate's runs and
// returns an error on a breach.
func checkQuiet(limits quietLimits, previous, candidate []workMeters) error {
	runs := quietRuns(candidate)
	reads := make([]string, len(candidate))
	unread := false
	for i, m := range candidate {
		reads[i] = strconv.Itoa(m.chartReads)
		unread = unread || m.chartReads == 0
	}
	breaches, hints, err := limits.judge(runs, quietRuns(previous))
	if err != nil {
		return err
	}
	fmt.Printf("work-compare: quiet stretch: the followed chart of %s was read %s times in the runs\n", chartSymbol, strings.Join(reads, ", "))
	for _, h := range hints {
		fmt.Println("work-compare: quiet stretch:", h)
	}
	if len(breaches) > 0 {
		return fmt.Errorf("the candidate saves more in the quiet stretch, where nothing happens, than quiet-limits.txt allows:\n  %s\nclear it by fixing the save, or by changing internal/cmd/store-compat/quiet-limits.txt with the reason in the same commit",
			strings.Join(breaches, "\n  "))
	}
	if unread {
		return fmt.Errorf("a run's quiet stretch saw no read of the followed chart of %s, so it cannot say that such a read saves nothing: the machine was too slow for the script, or the daemon no longer follows the chart", chartSymbol)
	}
	fmt.Printf("work-compare: OK: the candidate's quiet stretch is within the limits of %d listed types, and no other type saved\n", len(limits.most))
	return nil
}

// quietRuns is each run's saves in the quiet stretch.
func quietRuns(meters []workMeters) []map[string]int64 {
	runs := make([]map[string]int64, len(meters))
	for i, m := range meters {
		runs[i] = m.quiet
	}
	return runs
}
