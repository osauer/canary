// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package scorecard

import (
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The witness tests: what the option readings say of a book whose truth is
// planted (witness_test.go builds the books). They run in the default gate
// on a number of books the race detector affords; SCORECARD_WITNESS_BOOKS
// raises it for the design record. Every bound is fixed by the number of
// books, three standard errors from the stated rate, never tuned to a
// result.

// witnessReading is what one book's entries stream read at one horizon.
type witnessReading struct {
	wrapperMean, wrapperLow, wrapperHigh float64
	runs                                 int
	move, moveLow, moveMiddle, moveHigh  float64
	score                                float64
}

func witnessBooks(t *testing.T, standard int) int {
	t.Helper()
	if raw := os.Getenv("SCORECARD_WITNESS_BOOKS"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return standard
}

// witnessRun evaluates books in parallel and returns each book's entries
// reading at every horizon, in Horizons order.
func witnessRun(t *testing.T, books int, spec func(book int) witnessSpec) [][]witnessReading {
	t.Helper()
	out := make([][]witnessReading, books)
	var failed sync.Once
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for book := range books {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			res := Evaluate(newWitnessBook(spec(book)))
			readings := make([]witnessReading, 0, len(Horizons))
			for _, h := range Horizons {
				sleeve, ok := sleeveAt(res, SleeveOwner, rpc.ScorecardStreamEntries, h)
				if !ok || sleeve.Wrapper == nil || sleeve.RealisedVsImplied == nil || sleeve.RealisedVsImplied.NoSkillLow == nil || sleeve.DirectionalScore == nil {
					failed.Do(func() { t.Errorf("book %d horizon %d: a reading is missing: %+v", book, h, sleeve) })
					return
				}
				move := sleeve.RealisedVsImplied
				readings = append(readings, witnessReading{
					wrapperMean: sleeve.Wrapper.MeanBase, wrapperLow: sleeve.Wrapper.CILow, wrapperHigh: sleeve.Wrapper.CIHigh, runs: sleeve.Wrapper.Runs,
					move: move.Median, moveLow: *move.NoSkillLow, moveMiddle: *move.NoSkillMedian, moveHigh: *move.NoSkillHigh, score: *sleeve.DirectionalScore,
				})
			}
			out[book] = readings
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	return out
}

// across collects one figure of every book at one horizon.
func across(books [][]witnessReading, horizon int, read func(witnessReading) float64) []float64 {
	out := make([]float64, 0, len(books))
	for _, readings := range books {
		out = append(out, read(readings[horizon]))
	}
	return out
}

func share(values []float64, is func(float64) bool) float64 {
	n := 0
	for _, v := range values {
		if is(v) {
			n++
		}
	}
	return float64(n) / float64(len(values))
}

// standardError is the standard error of the mean of values.
func standardError(values []float64) float64 {
	return sampleSD(values) / math.Sqrt(float64(len(values)))
}

// TestWitnessNoSkillWrapper: options bought at fair value on days that carry
// no information, in a world without interest. The wrapper's true mean is
// exactly zero and so is the directional score.
func TestWitnessNoSkillWrapper(t *testing.T) {
	t.Parallel()
	n := witnessBooks(t, 120)
	books := witnessRun(t, n, func(book int) witnessSpec {
		return witnessSpec{seed: uint64(1000 + book), weeks: 40, perWeek: 3, pool: 30}
	})
	for hi, h := range Horizons {
		means := across(books, hi, func(r witnessReading) float64 { return r.wrapperMean })
		above := share(across(books, hi, func(r witnessReading) float64 { return r.wrapperLow }), func(low float64) bool { return low > 0 })
		below := share(across(books, hi, func(r witnessReading) float64 { return r.wrapperHigh }), func(high float64) bool { return high < 0 })
		scores := across(books, hi, func(r witnessReading) float64 { return r.score })
		t.Logf("%d sessions, %d no-skill books: wrapper mean %+.1f ± %.1f over %.0f runs; interval wholly above zero %.1f%%, wholly below %.1f%% (2.5%% stated each side); directional score %+.3f ± %.3f",
			h, n, mean(means), standardError(means), mean(across(books, hi, func(r witnessReading) float64 { return float64(r.runs) })), 100*above, 100*below, mean(scores), standardError(scores))

		// The world's own truth, so a fault in the book builder or a bias in
		// the wrapper cannot hide behind the interval: the mean is zero.
		if math.Abs(mean(means)) > 3*standardError(means) {
			t.Errorf("%d sessions: the wrapper of a no-skill book averages %+.1f ± %.1f, not zero", h, mean(means), standardError(means))
		}
		// The claim the interval is read for: "the option beat the stock".
		// A no-skill book may read so at the stated 2.5%.
		if bound := falseExclusionBound(0.025, n); above > bound {
			t.Errorf("%d sessions: the interval sat wholly above zero in %.1f%% of %d no-skill books; at most %.1f%% by chance at the stated 2.5%%", h, 100*above, n, 100*bound)
		}
		// The other side is not at its stated rate, and no redraw of the
		// sample can put it there: the mean of bought options rests on rare
		// large gains, most samples hold none, and the interval then sits
		// under zero. Percentile and studentized redraws by decision,
		// name-week, run, name and week all read 8% to 17% on these books
		// (2026-12-19). The method text and the CLI say "about one no-skill
		// book in ten"; this holds them to it.
		if below > 0.15 {
			t.Errorf("%d sessions: the interval sat wholly below zero in %.1f%% of %d no-skill books; the method text says about one in ten", h, 100*below, n)
		}
		if math.Abs(mean(scores)) > 3*standardError(scores) {
			t.Errorf("%d sessions: the directional score of a no-skill book averages %+.3f ± %.3f, not zero", h, mean(scores), standardError(scores))
		}
	}
}

// TestWitnessNoSkillMoveBand: the same no-skill book in a world at the
// scorecard's own interest rate, where the implied volatility it inverts is
// the volatility every option was priced at. The realised-vs-implied median
// lies in its own no-skill band at the stated rate, around the band's
// middle, and the band stays under 1.
func TestWitnessNoSkillMoveBand(t *testing.T) {
	t.Parallel()
	n := witnessBooks(t, 120)
	books := witnessRun(t, n, func(book int) witnessSpec {
		return witnessSpec{seed: uint64(3000 + book), weeks: 40, perWeek: 3, pool: 30, rate: RiskFreeRate}
	})
	for hi, h := range Horizons {
		inside := 0
		var ratios []float64
		for _, readings := range books {
			r := readings[hi]
			if r.moveLow <= r.move && r.move <= r.moveHigh {
				inside++
			}
			ratios = append(ratios, r.move/r.moveMiddle)
		}
		insideShare := float64(inside) / float64(n)
		t.Logf("%d sessions, %d fairly priced books: realised/implied %.3f, inside its no-skill band %.1f%% (95%% stated; band %.3f to %.3f on average), %.3f ± %.3f of the band's middle",
			h, n, mean(across(books, hi, func(r witnessReading) float64 { return r.move })), 100*insideShare,
			mean(across(books, hi, func(r witnessReading) float64 { return r.moveLow })), mean(across(books, hi, func(r witnessReading) float64 { return r.moveHigh })), mean(ratios), standardError(ratios))
		if floor := 0.95 - 3*math.Sqrt(0.95*0.05/float64(n)); insideShare < floor {
			t.Errorf("%d sessions: the realised-vs-implied median lay inside its no-skill band in %.1f%% of %d fairly priced books; at least %.1f%% at the stated 95%%", h, 100*insideShare, n, 100*floor)
		}
		if math.Abs(mean(ratios)-1) > 3*standardError(ratios) {
			t.Errorf("%d sessions: a fairly priced book reads %.3f ± %.3f of its no-skill middle, not 1", h, mean(ratios), standardError(ratios))
		}
		// 1, the reference the bare figure was read against, lies over the
		// band: in nearly every book, and far over its middle.
		middles := across(books, hi, func(r witnessReading) float64 { return r.moveMiddle })
		if reaches := share(across(books, hi, func(r witnessReading) float64 { return r.moveHigh }), func(high float64) bool { return high >= 1 }); reaches > 0.05 || mean(middles) > 0.75 {
			t.Errorf("%d sessions: the no-skill band reached 1 in %.1f%% of fairly priced books, its middle %.3f on average", h, 100*reaches, mean(middles))
		}
	}
}

// TestWitnessPlantedDirectionIsRecovered: the names drift the decisions' way
// by a known amount; the directional score at the primary horizon reads it.
func TestWitnessPlantedDirectionIsRecovered(t *testing.T) {
	t.Parallel()
	const planted = 0.3
	n := witnessBooks(t, 24)
	books := witnessRun(t, n, func(book int) witnessSpec {
		return witnessSpec{seed: uint64(5000 + book), weeks: 40, perWeek: 3, pool: 30, score: planted}
	})
	scores := across(books, horizonIndex(PrimaryHorizon), func(r witnessReading) float64 { return r.score })
	t.Logf("planted directional score %.2f, read %.3f ± %.3f over %d books", planted, mean(scores), standardError(scores), n)
	if math.Abs(mean(scores)-planted) > 3*standardError(scores) {
		t.Fatalf("planted a directional score of %.2f, read %.3f ± %.3f", planted, mean(scores), standardError(scores))
	}
}

// TestWitnessCheapVolatilityIsRead: every option is priced at three quarters
// of the volatility its name then realises. The realised-vs-implied median
// reads the planted ratio against its no-skill middle and leaves the band,
// and the wrapper's mean is positive.
func TestWitnessCheapVolatilityIsRead(t *testing.T) {
	t.Parallel()
	const discount = 0.25
	n := witnessBooks(t, 24)
	books := witnessRun(t, n, func(book int) witnessSpec {
		return witnessSpec{seed: uint64(7000 + book), weeks: 40, perWeek: 3, pool: 30, rate: RiskFreeRate, volDiscount: discount}
	})
	for hi, h := range Horizons {
		var ratios []float64
		over := 0
		for _, readings := range books {
			r := readings[hi]
			ratios = append(ratios, r.move/r.moveMiddle)
			if r.move > r.moveHigh {
				over++
			}
		}
		means := across(books, hi, func(r witnessReading) float64 { return r.wrapperMean })
		beat := share(across(books, hi, func(r witnessReading) float64 { return r.wrapperLow }), func(low float64) bool { return low > 0 })
		want := 1 / (1 - discount)
		t.Logf("%d sessions: realised/implied over its no-skill middle %.3f ± %.3f (planted %.3f), over the band in %d of %d books; wrapper mean %+.1f ± %.1f, interval wholly above zero in %.0f%%",
			h, mean(ratios), standardError(ratios), want, over, n, mean(means), standardError(means), 100*beat)
		if math.Abs(mean(ratios)-want) > 3*standardError(ratios) {
			t.Errorf("%d sessions: realised over implied read %.3f of its no-skill middle, planted %.3f", h, mean(ratios), want)
		}
		if over*2 < n {
			t.Errorf("%d sessions: options priced at %.0f%% of realised volatility read over the no-skill band in only %d of %d books", h, 100*(1-discount), over, n)
		}
		if mean(means) < 3*standardError(means) {
			t.Errorf("%d sessions: the wrapper of cheap options averages %+.1f ± %.1f, not above zero", h, mean(means), standardError(means))
		}
	}
}

// TestWitnessFillTimingIsNotOptionAdvantage: the fills come one daily
// standard deviation before the session closes the decision's way, and the
// closes are a no-skill book's. Intraday timing is not the option beating
// the stock: the wrapper's mean stays zero and its interval reads "beat the
// stock" no more often than stated.
func TestWitnessFillTimingIsNotOptionAdvantage(t *testing.T) {
	t.Parallel()
	n := witnessBooks(t, 32)
	books := witnessRun(t, n, func(book int) witnessSpec {
		return witnessSpec{seed: uint64(9000 + book), weeks: 40, perWeek: 3, pool: 30, fillDrift: 1}
	})
	for hi, h := range Horizons {
		means := across(books, hi, func(r witnessReading) float64 { return r.wrapperMean })
		above := share(across(books, hi, func(r witnessReading) float64 { return r.wrapperLow }), func(low float64) bool { return low > 0 })
		t.Logf("%d sessions, fills timed one daily sd ahead of the close: wrapper mean %+.1f ± %.1f, interval wholly above zero %.1f%%", h, mean(means), standardError(means), 100*above)
		if math.Abs(mean(means)) > 3*standardError(means) {
			t.Errorf("%d sessions: intraday timing reads as a wrapper of %+.1f ± %.1f", h, mean(means), standardError(means))
		}
		if bound := falseExclusionBound(0.025, n); above > bound {
			t.Errorf("%d sessions: intraday timing put the interval wholly above zero in %.1f%% of %d books; at most %.1f%% by chance", h, 100*above, n, 100*bound)
		}
	}
}

// TestMedianInPlaceIsTheMedian holds the selection the no-skill redraws use
// to the plain definition, on every length and on ties.
func TestMedianInPlaceIsTheMedian(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(5, 6))
	for n := range 60 {
		for range 20 {
			values := make([]float64, n)
			for i := range values {
				values[i] = math.Round(10 * rng.NormFloat64())
			}
			want := median(values)
			if got := medianInPlace(values); got != want {
				t.Fatalf("median of %d values = %v, want %v", n, got, want)
			}
		}
	}
}
