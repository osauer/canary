// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	// workNameWidth and workFigureWidth lay the list out in 80 columns: two
	// of indent, the name, and four figures.
	workNameWidth   = 38
	workFigureWidth = 10
	// workTypesShown is how many stored types the screen lists; --json has
	// them all.
	workTypesShown = 12
)

// renderStatusWork prints what Canary saved beside what happened on the
// account: the orders, fills and statements first, then the saves in all and
// the types that were saved most. It draws no verdict; a save with nothing
// beside it is for the reader to ask about.
func renderStatusWork(env *Env, out io.Writer, work *rpc.WorkList) {
	if work == nil {
		return
	}
	if work.Day == nil {
		statusGroup(env, out, "Saved to disk")
		statusHealthRow(env, out, "Since start", "nothing to compare with yet; the first figures follow within the hour")
		renderWorkStanding(env, out, work)
		return
	}
	day, week := work.Day, work.Week
	// A week that reaches no further back than the day says nothing more.
	showWeek := week != nil && week.Seconds > day.Seconds
	heads := []string{workSpan(day.Seconds, 24*time.Hour), "US closed", "est. size", ""}
	if showWeek {
		heads[3] = workSpan(week.Seconds, 7*24*time.Hour)
	}
	fmt.Fprintf(out, "\n%s%s\n", env.bold(padRightVisible("Saved to disk", workNameWidth+2)), env.dim(strings.TrimRight(workFigures(heads...), " ")))
	row := func(name string, figures ...string) {
		fmt.Fprintf(out, "  %s%s\n", env.dim(padRightVisible(workName(name), workNameWidth)), strings.TrimRight(workFigures(figures...), " "))
	}
	activity := func(name string, d rpc.WorkCount, w func(*rpc.WorkWindow) rpc.WorkCount) {
		last := ""
		if showWeek {
			last = workCount(w(week).Count)
		}
		row(name, workCount(d.Count), workCount(d.Closed), "", last)
	}
	activity("Orders sent", day.OrdersSent, func(w *rpc.WorkWindow) rpc.WorkCount { return w.OrdersSent })
	activity("Fills", day.Fills, func(w *rpc.WorkWindow) rpc.WorkCount { return w.Fills })
	activity("Statements read", day.StatementFiles, func(w *rpc.WorkWindow) rpc.WorkCount { return w.StatementFiles })
	last := ""
	if showWeek {
		last = workCount(week.Commits.Count)
	}
	row("Saves, all types", workCount(day.Commits.Count), workCount(day.Commits.Closed), workBytes(day.Bytes.Count), last)
	if len(work.Types) > 0 {
		fmt.Fprintln(out)
	}
	for i, t := range work.Types {
		if i == workTypesShown {
			fmt.Fprintf(out, "  %s\n", env.dim(fmt.Sprintf("%d more types: canary status --details --json", len(work.Types)-workTypesShown)))
			break
		}
		last := ""
		if showWeek {
			last = workCount(t.Week.Count)
		}
		row(sanitizeRunText(t.Name), workCount(t.Day.Count), workCount(t.Day.Closed), workBytes(t.Day.Bytes), last)
	}
	fmt.Fprintln(out)
	if day.CPUSeconds != nil && day.Seconds > 0 {
		value := fmt.Sprintf("%.1f%% of one core in %s", 100**day.CPUSeconds/float64(day.Seconds), heads[0])
		if showWeek && week.CPUSeconds != nil {
			value += fmt.Sprintf(" · %.1f%% in %s", 100**week.CPUSeconds/float64(week.Seconds), heads[3])
		}
		statusHealthRow(env, out, "Processor", value)
	}
	renderWorkStanding(env, out, work)
	fmt.Fprintln(out)
	for _, line := range wrapVisibleText("US closed: the part of the first column saved while the US market was shut, when little should change. Est. size: saves times the type's size now; a save replaces what was there, so the database grows far less.", max(1, terminalTextWidth(out)-2)) {
		fmt.Fprintln(out, "  "+env.dim(line))
	}
}

// renderWorkStanding prints the figures that are a standing, not a window:
// the database's size and the memory held.
func renderWorkStanding(env *Env, out io.Writer, work *rpc.WorkList) {
	database := chainsBytes(work.DatabaseBytes) + " · " + chainsBytes(work.UnusedBytes) + " of it unused"
	if work.Day != nil && work.Day.DatabaseGrowthBytes != 0 {
		verb := "grew"
		growth := work.Day.DatabaseGrowthBytes
		if growth < 0 {
			verb, growth = "shrank", -growth
		}
		database += " · " + verb + " " + chainsBytes(growth) + " in " + workSpan(work.Day.Seconds, 24*time.Hour)
	}
	statusHealthRow(env, out, "Database", database)
	if work.HeapBytes > 0 {
		memory := chainsBytes(work.HeapBytes) + " in use"
		if work.PeakMemoryBytes > 0 {
			memory += " · " + chainsBytes(work.PeakMemoryBytes) + " at most since start"
		}
		statusHealthRow(env, out, "Memory", memory)
	}
}

// workSpan names a window by how far back it really reaches: the full window
// by its name, a shorter or longer one by its own length.
func workSpan(seconds int64, full time.Duration) string {
	span := time.Duration(seconds) * time.Second
	if span >= full-full/24 && span <= full+full/24 {
		if full >= 48*time.Hour {
			return fmt.Sprintf("%d days", int(full/(24*time.Hour)))
		}
		return fmt.Sprintf("%d hours", int(full/time.Hour))
	}
	switch {
	case span < 90*time.Second:
		return workPlural(int(span/time.Second), "second")
	case span < 90*time.Minute:
		return workPlural(int(span.Round(time.Minute)/time.Minute), "minute")
	case span < 36*time.Hour:
		return workPlural(int(span.Round(time.Hour)/time.Hour), "hour")
	default:
		return workPlural(int(span.Round(24*time.Hour)/(24*time.Hour)), "day")
	}
}

func workPlural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

// workBytes is a payload size; nothing saved is a plain zero.
func workBytes(n int64) string {
	if n == 0 {
		return "0"
	}
	return chainsBytes(n)
}

func workCount(n int64) string { return groupThousands(strconv.FormatInt(n, 10)) }

func workFigures(figures ...string) string {
	var b strings.Builder
	for _, f := range figures {
		b.WriteString(strings.Repeat(" ", max(1, workFigureWidth-visibleLen(f))))
		b.WriteString(f)
	}
	return b.String()
}

// workName fits a stored type's name into its column.
func workName(name string) string {
	if r := []rune(name); len(r) > workNameWidth-1 {
		return string(r[:workNameWidth-2]) + "…"
	}
	return name
}
