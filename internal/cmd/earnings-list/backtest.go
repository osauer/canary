// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/breadth/spx"
	"github.com/osauer/canary/v4/internal/earningsdates"
)

// The bar a group's windows must pass before they could clear a rule. Each
// is measured on measured quarters only.
const (
	barEarly     = 0.25 // percent of releases before the window opened or after the report
	barLate      = 0.25 // percent of releases after the window ended
	barWithin    = 99.0 // percent within the guard, all years
	barWorstYear = 98.0 // percent within the guard, worst year
)

var (
	// The backtest scores releases from targetsFrom and needs estimates
	// from historyFrom to judge whether a quarter was measured.
	historyFrom = time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)
	targetsFrom = time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	pairingFrom = "2018-01-01"
)

// groupStats is the backtest for one group of companies.
type groupStats struct {
	companies, withRelease, measuredToday int
	reports, paired                       int
	quarters, exact, within               int
	measured, early, late, measuredWithin int
	years                                 map[int][2]int // year: within, measured
}

func (g *groupStats) add(q quarter) {
	g.quarters++
	if q.miss == 0 {
		g.exact++
	}
	if abs(q.miss) <= earningsdates.Guard {
		g.within++
	}
	if !q.measured {
		return
	}
	g.measured++
	inside := abs(q.miss) <= earningsdates.Guard
	if q.early {
		g.early++
	}
	if q.late {
		g.late++
	}
	year := g.years[q.year]
	year[1]++
	if inside {
		g.measuredWithin++
		year[0]++
	}
	g.years[q.year] = year
}

type quarter struct {
	year        int
	miss        int
	measured    bool
	early, late bool
}

func abs(n int) int { return max(n, -n) }

func backtest(ctx context.Context, stdout io.Writer, archivePath string) error {
	companies, err := tickerMap(ctx)
	if err != nil {
		return err
	}
	if archivePath == "" {
		path, _, err := downloadArchive(ctx)
		if err != nil {
			return err
		}
		defer os.Remove(path)
		archivePath = path
	}
	source, err := openArchive(archivePath)
	if err != nil {
		return err
	}
	defer source.Close()

	members, membersAsOf := spx.MemberList()
	inIndex := map[string]bool{}
	for _, symbol := range members {
		inIndex[strings.ReplaceAll(symbol, ".", "-")] = true
	}
	order := []string{"S&P 500", "Other NYSE", "Other Nasdaq"}
	groups := map[string]*groupStats{}
	for _, name := range order {
		groups[name] = &groupStats{years: map[int][2]int{}}
	}
	through := ""
	for _, c := range companies {
		read, err := source.read(c.cik, "")
		if err != nil {
			continue
		}
		through = max(through, read.newest)
		name := "Other " + c.exchange
		for _, symbol := range c.symbols {
			if inIndex[symbol] {
				name = "S&P 500"
			}
		}
		scoreCompany(groups[name], read)
	}

	fmt.Fprintf(stdout, "Earnings windows backtest: releases %s to %s, weekdays as sessions, guard %d, %d measured quarters needed.\n",
		targetsFrom.Format(time.DateOnly), through, earningsdates.Guard, earningsdates.ScoredQuarters)
	fmt.Fprintf(stdout, "S&P 500 members as of %s; every other company SEC lists on NYSE or Nasdaq by its exchange.\n\n", membersAsOf.Format(time.DateOnly))
	for _, name := range order {
		printGroup(stdout, name, groups[name])
	}
	return nil
}

// scoreCompany walks a company's releases in order, scoring each estimate
// against what was known before it.
func scoreCompany(g *groupStats, read filer) {
	g.companies++
	periods := map[string]bool{}
	for _, f := range read.filings {
		if (f.Form == earningsdates.Form10Q || f.Form == earningsdates.Form10K || f.Form == earningsdates.Form10QT || f.Form == earningsdates.Form10KT) && f.Report >= pairingFrom {
			periods[f.Report] = true
		}
	}
	releases := earningsdates.Releases(read.filings)
	for _, r := range releases {
		if r.PeriodEnd.Format(time.DateOnly) >= pairingFrom {
			g.paired++
		}
	}
	g.reports += len(periods)

	var misses []int
	released := false
	for i, r := range releases {
		if r.Date.Before(historyFrom) {
			continue
		}
		lastYear, ok := earningsdates.LastYear(releases[:i], r.PeriodEnd)
		if !ok {
			continue
		}
		window := earningsdates.NewWindow(lastYear, read.category, earningsdates.Weekdays)
		miss := earningsdates.SessionsBetween(window.Estimate, r.Date, earningsdates.Weekdays)
		measured := earningsdates.Measured(misses)
		misses = append(misses, miss)
		if r.Date.Before(targetsFrom) {
			continue
		}
		released = true
		g.add(quarter{
			year:     r.Date.Year(),
			miss:     miss,
			measured: measured,
			early:    r.Date.Before(window.Opens) || r.Date.After(r.ReportFiled),
			late:     r.Date.After(window.Ends),
		})
	}
	if released {
		g.withRelease++
	}
	if earningsdates.Measured(misses) {
		g.measuredToday++
	}
}

func percent(part, whole int) float64 {
	if whole == 0 {
		return 0
	}
	return 100 * float64(part) / float64(whole)
}

func printGroup(w io.Writer, name string, g *groupStats) {
	fmt.Fprintf(w, "%s: %d companies, %d with a scored release, %d measured today\n", name, g.companies, g.withRelease, g.measuredToday)
	fmt.Fprintf(w, "  reports since %s paired with a release: %d of %d (%.1f%%)\n", pairingFrom, g.paired, g.reports, percent(g.paired, g.reports))
	fmt.Fprintf(w, "  all scored quarters: %d, exact %.1f%%, within %d sessions %.2f%%\n", g.quarters, percent(g.exact, g.quarters), earningsdates.Guard, percent(g.within, g.quarters))
	fmt.Fprintf(w, "  measured quarters: %d (%.1f%% of scored)\n", g.measured, percent(g.measured, g.quarters))
	worst, worstYear := 100.0, 0
	years := make([]int, 0, len(g.years))
	for year := range g.years {
		years = append(years, year)
	}
	slices.Sort(years)
	for _, year := range years {
		counts := g.years[year]
		if share := percent(counts[0], counts[1]); share < worst {
			worst, worstYear = share, year
		}
	}
	verdict := func(ok bool) string {
		if ok {
			return "pass"
		}
		return "FAIL"
	}
	early, late, within := percent(g.early, g.measured), percent(g.late, g.measured), percent(g.measuredWithin, g.measured)
	fmt.Fprintf(w, "  before the window or after the report: %.2f%% (bar %.2f%%) %s\n", early, barEarly, verdict(g.measured > 0 && early <= barEarly))
	fmt.Fprintf(w, "  after the window ended:                %.2f%% (bar %.2f%%) %s\n", late, barLate, verdict(g.measured > 0 && late <= barLate))
	fmt.Fprintf(w, "  within %d sessions:                     %.2f%% (bar %.1f%%) %s\n", earningsdates.Guard, within, barWithin, verdict(g.measured > 0 && within >= barWithin))
	fmt.Fprintf(w, "  worst year (%d):                     %.2f%% (bar %.1f%%) %s\n\n", worstYear, worst, barWorstYear, verdict(g.measured > 0 && worst >= barWorstYear))
}

func sortCompanies(companies []earningsdates.Company) {
	slices.SortFunc(companies, func(a, b earningsdates.Company) int { return cmp.Compare(a.CIK, b.CIK) })
}
