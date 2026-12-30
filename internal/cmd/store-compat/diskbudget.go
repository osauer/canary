// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The saves counted in quiet-limits.txt say how often the daemon saves, not
// what a save costs. macOS counts the cost: every byte a process has written
// to a file, the database's log, its checkpoints and the files beside it
// included, and it reports a program that writes too much in a day. So the
// candidate is also held to a budget of that count over the whole script.
//
// The count is read when the daemon has stopped in order and its process has
// ended, not when the script ends. SQLite writes each save to its log first
// and copies the log into the database in one checkpoint, which costs about
// as much again. A count taken while the daemon runs would be high or low by
// whether that checkpoint had come yet. The orderly stop does what is left of
// it, so every run's final count holds all of it.
//
// The budget finds a build that wastes writes in the script. The simulator's
// store is small and new and its day lasts eight minutes, so a build within
// the budget is not shown to stay within what macOS allows on a real day.

//go:embed disk-budget.txt
var diskBudgetFile string

// parseDiskBudget reads the one line that is no comment: the budget in MB
// (1,000,000 bytes, as macOS prints them), or the word report while no budget
// has been measured. It returns bytes, 0 for the word.
func parseDiskBudget(text string) (budget int64, err error) {
	const reportOnlyWord = "report"
	named := false
	for line := range strings.SplitSeq(text, "\n") {
		entry, _, _ := strings.Cut(line, "#")
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		mb, err := strconv.ParseFloat(entry, 64)
		if entry == reportOnlyWord {
			mb, err = 0, nil
		} else if err == nil && !(mb >= 0.1 && mb < 1e6) {
			err = strconv.ErrRange
		}
		if err != nil || named {
			return 0, fmt.Errorf("disk-budget.txt: want one line with the budget in MB, or report, not %q", line)
		}
		budget, named = int64(mb*1e6), true
	}
	if !named {
		return 0, errors.New("disk-budget.txt names no budget")
	}
	return budget, nil
}

// judgeDisk holds the median of the candidate's runs to the budget and says
// what it found. counted is whether this system keeps the count at all: one
// that does not judges nothing, while on one that does a run without a count
// is a failure, since a check that did not happen must not look like one that
// passed. Without a budget (0) it reports and fails nothing.
func judgeDisk(budget int64, runs []workMeters, counted bool) (string, error) {
	if !counted {
		return "disk writes: not judged, only macOS counts them", nil
	}
	median, seen, err := middleRun(runs)
	if budget == 0 {
		const unjudged = "disk writes: not judged, because no budget has been measured yet (disk-budget.txt)"
		if err != nil {
			return fmt.Sprintf("%s: %v", unjudged, err), nil
		}
		return fmt.Sprintf("%s: the candidate wrote %s MB in the middle one of its runs (%s), as macOS counts it", unjudged, megabytes(median), seen), nil
	}
	if err != nil {
		return "", fmt.Errorf("the disk budget cannot be judged: %w", err)
	}
	found := fmt.Sprintf("disk writes: the candidate wrote %s MB in the middle one of its runs (%s), as macOS counts it; the budget for this script is %s MB", megabytes(median), seen, megabytes(budget))
	if median > budget {
		return "", fmt.Errorf("%s\nclear it by finding what writes more (the stored types marked MORE above, or a save that costs more), or by measuring a new budget as internal/cmd/store-compat/disk-budget.txt says, with the reason in the same commit", found)
	}
	return found + ". It finds waste in the script and says nothing about a live day", nil
}

// middleRun is the median of what the runs wrote, and every run's figure.
func middleRun(runs []workMeters) (median int64, seen string, err error) {
	if len(runs) == 0 {
		return 0, "", errors.New("no run of the candidate")
	}
	written := make([]int64, len(runs))
	each := make([]string, len(runs))
	for i, run := range runs {
		if run.diskErr != nil {
			return 0, "", run.diskErr
		}
		// The start alone creates the store, so a count of nothing was not read
		// from where the counter is.
		if run.disk[2] <= 0 {
			return 0, "", errors.New("macOS gave a count of 0 bytes for a run that saved")
		}
		written[i], each[i] = run.disk[2], megabytes(run.disk[2])
	}
	slices.Sort(written)
	return written[len(written)/2], strings.Join(each, ", "), nil
}

func megabytes(bytes int64) string { return strconv.FormatFloat(float64(bytes)/1e6, 'f', 1, 64) }
