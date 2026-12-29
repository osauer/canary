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
// Sessions are simulated but the hour is the machine's, and some types save
// by the hour. The previous release runs in the same minutes, so it is the
// control: a type above its limit stops the release only when the
// candidate's highest run is also above the previous release's highest run.
// Otherwise it is reported with both builds' counts.
//
// That leaves one hole: what the previous release itself saves above a limit
// stops nothing. For most types this can only be the hour or the machine,
// because the limits are what that release's code saved, or less. It is
// something else when a save was fixed, and its limit lowered or its line
// removed, after the previous release: undoing that fix brings the candidate
// back to the previous release's count, and is reported instead of refused
// until the release with the fix is the previous one. The report line
// therefore names both causes, and the fix's own test has to hold it.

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
// is a breach, unless a run of the previous release saved the type at least
// as often as the candidate's highest: then it is shared. A previous release
// that did not run, or has a run without counts, excuses nothing. A hint
// names a limit no run reached.
func (l quietLimits) judge(runs, previous []map[string]int64) (breaches, shared, hints []string, err error) {
	names := map[string]bool{}
	for _, run := range runs {
		if run == nil {
			return nil, nil, nil, errors.New("the candidate's work list gave no counts for the quiet stretch, so its limits cannot be judged")
		}
		for name := range run {
			names[name] = true
		}
	}
	if len(runs) == 0 {
		return nil, nil, nil, errors.New("no run of the candidate to judge")
	}
	for name := range l.most {
		names[name] = true
	}
	for name := range l.reportOnly {
		names[name] = true
	}
	control := len(previous) > 0 && !slices.ContainsFunc(previous, func(run map[string]int64) bool { return run == nil })
	for _, name := range slices.Sorted(maps.Keys(names)) {
		most, seen := highest(runs, name)
		switch limit := l.most[name]; {
		case l.reportOnly[name]:
			hints = append(hints, fmt.Sprintf("%s: saved %s times in the runs (reported only, no limit)", name, seen))
		case most > limit:
			line := fmt.Sprintf("%s: limit %d, saved %s times in the runs", name, limit, seen)
			if !control {
				breaches = append(breaches, line)
				continue
			}
			before, seenBefore := highest(previous, name)
			line += fmt.Sprintf(", by the previous release %s times", seenBefore)
			if most > before {
				breaches = append(breaches, line)
				continue
			}
			shared = append(shared, line+": reported only, because the previous release saved it as often in the same minutes. The hour of the run or the machine does that, and so does undoing a fix made since that release. If this release was to save it less often, or the line comes back at other hours, fix the save; do not raise the limit")
		case most < limit:
			hints = append(hints, fmt.Sprintf("%s: limit %d, saved %s times in the runs: the limit can be lowered to %d unless its comment says the count varies", name, limit, seen, most))
		}
	}
	return breaches, shared, hints, nil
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

// checkQuiet prints what the limits say about the candidate's runs beside the
// previous release's, and returns an error on a breach.
func checkQuiet(limits quietLimits, previous, candidate []workMeters) error {
	runs := quietRuns(candidate)
	reads := make([]string, len(candidate))
	unread := false
	for i, m := range candidate {
		reads[i] = strconv.Itoa(m.chartReads)
		unread = unread || m.chartReads == 0
	}
	breaches, shared, hints, err := limits.judge(runs, quietRuns(previous))
	if err != nil {
		return err
	}
	fmt.Printf("work-compare: quiet stretch: the followed chart of %s was read %s times in the runs\n", chartSymbol, strings.Join(reads, ", "))
	for _, h := range slices.Concat(shared, hints) {
		fmt.Println("work-compare: quiet stretch:", h)
	}
	if len(breaches) > 0 {
		return fmt.Errorf("the candidate saves more in the quiet stretch, where nothing happens, than quiet-limits.txt allows:\n  %s\nclear it by fixing the save, or by changing internal/cmd/store-compat/quiet-limits.txt with the reason in the same commit",
			strings.Join(breaches, "\n  "))
	}
	if unread {
		return fmt.Errorf("a run's quiet stretch saw no read of the followed chart of %s, so it cannot say that such a read saves nothing: the machine was too slow for the script, or the daemon no longer follows the chart", chartSymbol)
	}
	if len(shared) > 0 {
		fmt.Printf("work-compare: OK: above the limit in the quiet stretch, but not above the previous release beside it: %d; every other type was within its limit\n", len(shared))
		return nil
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
