// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// edgeSaveEvery is how long the closes a running rebuild has read may wait for
// the disk. The broker's history allowance is sixty requests in ten minutes, so
// a crash costs at most about thirty reads again. Engineering bound.
const edgeSaveEvery = 5 * time.Minute

// EdgeSaves saves the cache of one rebuild: on the way only when the last save
// is edgeSaveEvery ago, and once at the end. Only the next rebuild reads the
// stored cache, and each save writes all of it.
type EdgeSaves struct {
	now     func() time.Time
	save    func(ctx context.Context, cache EdgeCloses) error
	last    time.Time
	waiting bool
}

// NewEdgeSaves starts the saves of a rebuild.
func NewEdgeSaves(now func() time.Time, save func(ctx context.Context, cache EdgeCloses) error) *EdgeSaves {
	return &EdgeSaves{now: now, save: save, last: now()}
}

// Changed takes a cache that differs from the one last saved.
func (e *EdgeSaves) Changed(ctx context.Context, cache EdgeCloses) error {
	e.waiting = true
	// A clock set back counts as due.
	if since := e.now().Sub(e.last); since >= 0 && since < edgeSaveEvery {
		return nil
	}
	return e.Finish(ctx, cache)
}

// Finish saves what waits. A rebuild calls it however it ends: a stop has
// canceled its context, and what it has read is saved all the same.
func (e *EdgeSaves) Finish(ctx context.Context, cache EdgeCloses) error {
	if !e.waiting {
		return nil
	}
	if err := e.save(context.WithoutCancel(ctx), cache); err != nil {
		return err
	}
	e.last, e.waiting = e.now(), false
	return nil
}

// OptionReads counts one rebuild's option history requests. unreachable
// stops the asking without a stamp; firstErr is the first failure's.
type OptionReads struct {
	asked, failed, skipped int
	unreachable            bool
	firstErr               error
}

// looksBroken reports that the first asks all failed and none answered.
func (r OptionReads) looksBroken() bool {
	return optionReadLooksBroken(r.failed, r.asked-r.failed)
}

// RefreshContracts reads the daily bars every due contract still needs
// into the cache, and tells save after each contract. It returns how many stock
// and ETF reads failed and how the option reads went; an option that cannot be
// read degrades nothing. A stop ends it, and the read it broke off is no
// failure.
func RefreshContracts(ctx context.Context, cache EdgeCloses, contracts []Contract, now time.Time, full bool,
	fetch func(ctx context.Context, spec Contract, lookback int) ([]edgecore.DailyBar, error), save func(ctx context.Context, cache EdgeCloses) error) (int, OptionReads, error) {
	fetchFailures := 0
	var options OptionReads
	for _, spec := range contracts {
		key := strconv.FormatInt(spec.ConID, 10)
		series := cache.Contracts[key]
		lookback, due := refreshPlan(now, full, series)
		if spec.Option {
			lookback, due = optionRefreshPlan(now, lookback, due, series)
		}
		if !due || !fetchDueAfterFailure(now, spec, series) {
			continue
		}
		if spec.Option {
			if options.unreachable {
				// No gateway: nothing can be asked, and nothing is
				// stamped. The reconnect's rebuild asks.
				continue
			}
			if options.looksBroken() {
				// The read itself is failing: do not send the rest of
				// the list after it. They are not stamped, so the next
				// rebuild starts with them.
				options.skipped++
				continue
			}
			options.asked++
		}
		bars, fetchErr := fetch(ctx, spec, lookback)
		if fetchErr != nil {
			if ctx.Err() != nil {
				return fetchFailures, options, ctx.Err()
			}
			if !spec.Option {
				fetchFailures++
				continue
			}
			// An option that cannot be read keeps what it has and is
			// asked again after optionRetryAfter. A contract with no
			// trade in the window is such a failure too.
			if errors.Is(fetchErr, ibkrlib.ErrIBKRUnavailable) {
				// Nothing was asked, so nothing failed: a daemon start
				// rebuilds before its gateway is up, and counting that
				// warned "0 answered" at every restart. The reconnect's rebuild asks at once.
				options.asked--
				options.unreachable = true
				continue
			}
			options.failed++
			if options.firstErr == nil {
				options.firstErr = fetchErr
			}
			series.ConID, series.Symbol, series.Currency, series.Option, series.FailedAt = spec.ConID, spec.Symbol, spec.Currency, true, now
			series.FailReason, series.FailedRead = failReason(fetchErr), optionReadVersion
			cache.Contracts[key] = series
			if err := save(ctx, cache); err != nil {
				return fetchFailures, options, err
			}
			continue
		}
		read := 0
		if spec.Option {
			read = optionReadVersion
		}
		series = edgeSeries{
			ConID: spec.ConID, Symbol: spec.Symbol, Currency: spec.Currency, Option: spec.Option, Read: read,
			FetchedAt: now, FullRevalidatedAt: series.FullRevalidatedAt,
			Bars: mergeBars(series.Bars, bars),
		}
		if lookback == FullLookbackDays {
			series.FullRevalidatedAt = now
		}
		cache.Contracts[key] = series
		if err := save(ctx, cache); err != nil {
			return fetchFailures, options, err
		}
	}
	return fetchFailures, options, nil
}

// Summary is the rebuild's option requests in one line, empty when it made
// none, and the reason the read looks broken, empty when it does not.
func (r OptionReads) Summary() (line, broken string) {
	if r.asked == 0 {
		return "", ""
	}
	line = fmt.Sprintf("Canary Edge: asked IBKR for the closes of %d live option contracts, %d answered", r.asked, r.asked-r.failed)
	if r.failed > 0 {
		line += fmt.Sprintf("; first failure: %s", failReason(r.firstErr))
	}
	if r.skipped > 0 {
		line += fmt.Sprintf("; %d more were not asked because the first %d all failed", r.skipped, optionBrokenAfter)
	}
	if r.looksBroken() {
		broken = failReason(r.firstErr)
	}
	return line, broken
}

// RefreshMarketContext reads the benchmark series into the cache.
//
// Benchmarks are explanatory context for every decision, and the three
// ETF proxies are also the US session calendar an option's horizons are
// counted on. A failed refresh keeps the last usable series and never
// degrades the publication: stock and ETF scores do not need it, a
// missing context series stays explicit by omission from the typed
// context arrays, and an option horizon past the last benchmark close
// has no figure until a later refresh brings the days.
func RefreshMarketContext(ctx context.Context, cache EdgeCloses, now time.Time, full bool,
	fetch func(ctx context.Context, symbol string, lookback int) ([]edgecore.DailyBar, error), save func(ctx context.Context, cache EdgeCloses) error) error {
	for _, benchmark := range edgecore.MarketBenchmarks() {
		series := cache.MarketContext[benchmark.Symbol]
		lookback, due := refreshPlan(now, full, series)
		if !due {
			continue
		}
		contextBars, fetchErr := fetch(ctx, benchmark.Symbol, lookback)
		if fetchErr != nil {
			continue
		}
		series = edgeSeries{
			Symbol: benchmark.Symbol, Currency: "USD", FetchedAt: now,
			FullRevalidatedAt: series.FullRevalidatedAt,
			Bars:              mergeBars(series.Bars, contextBars),
		}
		if lookback == FullLookbackDays {
			series.FullRevalidatedAt = now
		}
		cache.MarketContext[benchmark.Symbol] = series
		if err := save(ctx, cache); err != nil {
			return err
		}
	}
	return nil
}

// failReason is a failed read's error as one bounded line.
func failReason(err error) string {
	reason := strings.Join(strings.Fields(err.Error()), " ")
	if len(reason) > 240 {
		reason = reason[:240]
	}
	return reason
}
