// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package scorecard

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
)

// One regression per defect found in the option readings on 2026-12-19.
// Each failed on the code of that day; the known-answer witness
// (witness_readings_test.go) holds the readings to a planted truth end to
// end.

// asMap reads a served value the way a consumer does: by its JSON keys.
func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// falseExclusionBound is the most a 5% two-sided interval may miss the truth
// by chance over a number of independent trials: the nominal rate plus three
// binomial standard errors. It is fixed by the trial count, never tuned to a
// result.
func falseExclusionBound(nominal float64, trials int) float64 {
	return nominal + 3*math.Sqrt(nominal*(1-nominal)/float64(trials))
}

// TestWrapperIntervalRedrawsRunsNotDecisions: the wrappers of one name over
// overlapping horizons share that name's path, and the fills of one
// name-week share nearly all of it. An interval that redraws decisions one
// by one counts that shared noise as so many independent readings and
// excludes a true mean of zero far more often than the 5% it states.
func TestWrapperIntervalRedrawsRunsNotDecisions(t *testing.T) {
	t.Parallel()
	const trials = 400
	rng := rand.New(rand.NewPCG(41, 43))
	excluded := 0
	for trial := range trials {
		var decisions []Decision
		var scores []rpc.ScorecardHorizonScore
		for name := range 60 {
			// One name entered in three consecutive weeks: at ten sessions
			// the three horizons overlap, one run. Every wrapper in it
			// carries the run's shared draw, every wrapper of a name-week
			// the week's, and each fill a little of its own. The true mean
			// is zero.
			first := rng.IntN(30)
			shared := 3 * rng.NormFloat64()
			for week := range 3 {
				ofWeek := rng.NormFloat64()
				fills := 1 + rng.IntN(5)
				for fill := range fills {
					decisions = append(decisions, Decision{ID: fmt.Sprintf("t%d-n%d-w%d-f%d", trial, name, week, fill), Sleeve: "sim", UnderlyingConID: int64(name + 1),
						ExecutedAt: weekDay(first + week).Add(time.Duration(fill) * time.Hour)})
					scores = append(scores, rpc.ScorecardHorizonScore{Sessions: PrimaryHorizon, Matured: true, Z: new(0.0), MarketReturn: new(0.01),
						WrapperBase: new(shared + ofWeek + 0.5*rng.NormFloat64())})
				}
			}
		}
		got := sleeveEvidence("sim", rpc.ScorecardStreamEntries, PrimaryHorizon, decisions, scores)
		if got.Wrapper == nil {
			t.Fatal("no wrapper summary")
		}
		if got.Wrapper.CILow > 0 || got.Wrapper.CIHigh < 0 {
			excluded++
		}
	}
	rate, bound := float64(excluded)/trials, falseExclusionBound(0.05, trials)
	t.Logf("a true mean of zero lay outside the 95%% interval in %.1f%% of %d books (at most %.1f%% by chance)", 100*rate, trials, 100*bound)
	if rate > bound {
		t.Fatalf("the wrapper interval excluded a true mean of zero in %.1f%% of %d books; a 95%% interval may do so in at most %.1f%%", 100*rate, trials, 100*bound)
	}
}

// TestRealisedVsImpliedCarriesItsNoSkillBand: the realised-vs-implied median
// of fairly priced options is about 0.67, not 1, so a bare median reads as
// "moved less than priced". The reading must carry the band a no-skill book
// falls in, and that band must hold a fairly priced book's reading and not
// hold 1.
func TestRealisedVsImpliedCarriesItsNoSkillBand(t *testing.T) {
	t.Parallel()
	res := Evaluate(newWitnessBook(witnessSpec{seed: 7, weeks: 40, perWeek: 3, pool: 30, rate: RiskFreeRate}))
	sleeve, ok := sleeveAt(res, SleeveOwner, rpc.ScorecardStreamEntries, PrimaryHorizon)
	if !ok || sleeve.RealisedVsImplied == nil {
		t.Fatalf("no realised-vs-implied reading: %+v", sleeve.Unknown)
	}
	reading := asMap(t, sleeve.RealisedVsImplied)
	low, hasLow := reading["no_skill_low"].(float64)
	high, hasHigh := reading["no_skill_high"].(float64)
	if !hasLow || !hasHigh {
		t.Fatalf("the realised-vs-implied median %.2f is served with no reference: %v", sleeve.RealisedVsImplied.Median, reading)
	}
	median := sleeve.RealisedVsImplied.Median
	if !(low < median && median < high) {
		t.Fatalf("a fairly priced book reads %.3f, outside its own no-skill band %.3f to %.3f", median, low, high)
	}
	if high >= 1 || low <= 0.4 {
		t.Fatalf("no-skill band %.3f to %.3f: fairly priced normal moves read about 0.67, well under 1", low, high)
	}
	// Every decision's own ratio carries its reference too.
	for _, d := range res.Decisions {
		score := scoreAt(d, PrimaryHorizon)
		if score.RealisedVsImplied == nil {
			continue
		}
		own, has := asMap(t, score)["realised_vs_implied_no_skill"].(float64)
		if !has || own <= 0.4 || own >= 1 {
			t.Fatalf("decision %s reads %.2f with reference %v (has %v)", d.ID, *score.RealisedVsImplied, own, has)
		}
	}
}

// optionAtTheClose is one bought call on a synthetic name whose fill came
// while the underlying stood 3% under where the session closed. Every price
// is Black-Scholes at one volatility, so the option was neither cheap nor
// dear at any instant: the fill at the underlying's price at the fill, the
// statement marks at the closes.
type optionAtTheClose struct {
	decision          Decision
	underlying        []edge.DailyBar
	market            []edge.DailyBar
	entryIdx          int
	strike, vol       float64
	years             float64
	expiry            time.Time
	fill, markAtClose float64
}

func newOptionAtTheClose() optionAtTheClose {
	o := optionAtTheClose{underlying: syntheticBars(123, "2025-01-01", 420, 13, 100), market: syntheticBars(0, "2025-01-01", 420, 17, 400), entryIdx: 320, vol: 0.35}
	entry := o.underlying[o.entryIdx]
	o.strike = math.Round(entry.Close)
	o.expiry = entry.Day.AddDate(0, 0, 60)
	o.years = o.expiry.Sub(entry.Day).Hours() / 24 / 365
	o.fill = Price(entry.Close*0.97, o.strike, o.years, o.vol, RiskFreeRate, DividendYield, true)
	o.markAtClose = o.mark(o.entryIdx)
	o.decision = Decision{ID: "opt", Sleeve: SleeveOwner, Underlying: "ACME", UnderlyingConID: 123, ConID: 456, Symbol: "ACME CALL", Instrument: InstrumentOption,
		Option: &OptionContract{Expiry: o.expiry.Format(time.DateOnly), Strike: o.strike, Right: RightCall, Multiplier: 100}, Action: "open", Side: SideBuy, Sign: 1, Quantity: 2,
		FillPrice: &o.fill, Multiplier: new(100.0), Currency: "USD", ExecutionFX: new(0.9), ExecutedAt: entry.Day.Add(15 * time.Hour), PositionAfter: 2}
	return o
}

// mark is the option's value at one session's close.
func (o optionAtTheClose) mark(idx int) float64 {
	bar := o.underlying[idx]
	return Price(bar.Close, o.strike, o.expiry.Sub(bar.Day).Hours()/24/365, o.vol, RiskFreeRate, DividendYield, true)
}

func (o optionAtTheClose) marks(indices ...int) map[int64][]edge.ContractMark {
	out := map[int64][]edge.ContractMark{}
	for _, idx := range indices {
		out[456] = append(out[456], edge.ContractMark{Day: o.underlying[idx].Day, Price: o.mark(idx)})
	}
	return out
}

func (o optionAtTheClose) evaluate(marks map[int64][]edge.ContractMark, more ...Decision) rpc.ScorecardDecision {
	res := Evaluate(Input{AsOf: day("2026-12-01"), BaseCurrency: "EUR", Decisions: append([]Decision{o.decision}, more...),
		History: History{Market: o.market, Underlying: map[int64][]edge.DailyBar{123: o.underlying}}, Marks: marks})
	return decisionByID(res, "opt")
}

// TestOptionReadingsStartAtTheEntryClose: the underlying's history holds
// closes, the fill is an intraday price. Inverting the fill against the
// close reads the underlying's move between the two as cheap or dear
// volatility, and a wrapper whose option leg starts at the fill while its
// stock leg starts at the close books that move as the option's advantage.
// Both readings start at the close, from the statement's mark of the option
// that day, or are unknown.
func TestOptionReadingsStartAtTheEntryClose(t *testing.T) {
	t.Parallel()
	o := newOptionAtTheClose()
	horizonIdx := o.entryIdx + PrimaryHorizon
	entryClose, horizonClose := o.underlying[o.entryIdx].Close, o.underlying[horizonIdx].Close

	got := o.evaluate(o.marks(o.entryIdx, horizonIdx))
	if got.Entry.ImpliedVol == nil || math.Abs(*got.Entry.ImpliedVol-o.vol) > 1e-5 {
		t.Fatalf("implied volatility = %v, want the %.2f every price was made at: the fill was inverted against a close the underlying reached only later", deref(got.Entry.ImpliedVol), o.vol)
	}
	delta := Delta(entryClose, o.strike, o.years, o.vol, RiskFreeRate, DividendYield, true)
	if got.Entry.Delta == nil || math.Abs(*got.Entry.Delta-delta) > 1e-6 {
		t.Fatalf("delta = %v, want %v at the close", deref(got.Entry.Delta), delta)
	}
	score := scoreAt(got, PrimaryHorizon)
	want := 2*100*(o.mark(horizonIdx)-o.markAtClose)*0.9 - delta*100*2*(horizonClose-entryClose)*0.9
	if score.WrapperBase == nil || math.Abs(*score.WrapperBase-want) > 1e-6 {
		t.Fatalf("wrapper = %v, want %.4f with both legs from the entry close; the difference %.2f is the underlying's move between the fill and the close, booked to the option",
			deref(score.WrapperBase), want, deref(score.WrapperBase)-want)
	}
	wantRVI := math.Abs(math.Log(horizonClose/entryClose)) / (o.vol * math.Sqrt(float64(PrimaryHorizon)/252))
	if score.RealisedVsImplied == nil || math.Abs(*score.RealisedVsImplied-wantRVI) > 1e-5 {
		t.Fatalf("realised vs implied = %v, want %v", deref(score.RealisedVsImplied), wantRVI)
	}

	// Without the option's mark on the execution day nothing values it at
	// the close: both readings are unknown and say why; the direction score
	// stands.
	bare := o.evaluate(o.marks(horizonIdx))
	score = scoreAt(bare, PrimaryHorizon)
	if bare.Entry.ImpliedVol != nil || score.RealisedVsImplied != nil || score.WrapperBase != nil || score.WrapperReason != "entry_mark_unavailable" || score.RVIReason != "entry_mark_unavailable" || score.Z == nil {
		t.Fatalf("without an entry-day mark: implied volatility %v, score %+v", deref(bare.Entry.ImpliedVol), score)
	}
}

// TestWrapperEndsAtTheLastCloseHeld: a position closed before the horizon
// was held through the close before that fill and no further. Ending the
// option leg at the closing fill and the stock leg at that session's close
// mixes an intraday price with a close, the same fault as at entry.
func TestWrapperEndsAtTheLastCloseHeld(t *testing.T) {
	t.Parallel()
	o := newOptionAtTheClose()
	exitAt := func(sessions int) Decision {
		bar := o.underlying[o.entryIdx+sessions]
		// Sold while the underlying stood 4% over where that session closed.
		price := Price(bar.Close*1.04, o.strike, o.expiry.Sub(bar.Day).Hours()/24/365, o.vol, RiskFreeRate, DividendYield, true)
		exit := o.decision
		exit.ID, exit.Action, exit.Side, exit.Sign, exit.FillPrice, exit.PositionAfter, exit.ExecutedAt = "exit", "exit", SideSell, -1, &price, 0, bar.Day.Add(15*time.Hour)
		return exit
	}
	entryClose := o.underlying[o.entryIdx].Close
	delta := Delta(entryClose, o.strike, o.years, o.vol, RiskFreeRate, DividendYield, true)

	// Closed on the fourth session after entry: both legs end at the third
	// session's close.
	lastHeld := o.entryIdx + 3
	got := scoreAt(o.evaluate(o.marks(o.entryIdx, lastHeld), exitAt(4)), PrimaryHorizon)
	want := 2*100*(o.mark(lastHeld)-o.markAtClose)*0.9 - delta*100*2*(o.underlying[lastHeld].Close-entryClose)*0.9
	if got.WrapperBase == nil || math.Abs(*got.WrapperBase-want) > 1e-6 {
		t.Fatalf("wrapper = %v (%s), want %.4f to the last close held; the difference %.2f is the underlying's move between the closing fill and that session's close",
			deref(got.WrapperBase), got.WrapperReason, want, deref(got.WrapperBase)-want)
	}

	// Closed on the session after entry: no second close was held, so no
	// close-to-close span exists to compare option and stock over.
	got = scoreAt(o.evaluate(o.marks(o.entryIdx), exitAt(1)), PrimaryHorizon)
	if got.WrapperBase != nil || got.WrapperReason != "closed_before_next_close" {
		t.Fatalf("closed before a second close: wrapper %v, reason %q", deref(got.WrapperBase), got.WrapperReason)
	}
}

// TestWeeksRemainingIsWhatIsLeft: the weeks projection divided the whole
// requirement by the pace, the weeks already behind the sleeve included,
// under a name that reads as what is left.
func TestWeeksRemainingIsWhatIsLeft(t *testing.T) {
	t.Parallel()
	var decisions []Decision
	var scores []rpc.ScorecardHorizonScore
	for week := range 30 {
		for name := range 4 {
			decisions = append(decisions, Decision{ID: fmt.Sprintf("w%d-n%d", week, name), Sleeve: "sim", UnderlyingConID: int64(week*4 + name + 1), ExecutedAt: weekDay(week)})
			scores = append(scores, rpc.ScorecardHorizonScore{Sessions: PrimaryHorizon, Matured: true, Z: new(0.2), MarketReturn: new(0.01)})
		}
	}
	got := sleeveEvidence("sim", rpc.ScorecardStreamEntries, PrimaryHorizon, decisions, scores)
	if got.UnitsToEstablish == nil || got.WeeksToEstablish == nil || got.Weeks != 30 {
		t.Fatalf("projection = %+v", got)
	}
	pace := got.EffectiveUnits / float64(got.Weeks)
	want := math.Ceil((float64(*got.UnitsToEstablish) - got.EffectiveUnits) / pace)
	remaining, has := asMap(t, got)["weeks_remaining"].(float64)
	if !has {
		t.Fatalf("no weeks_remaining: weeks_to_establish %d is the whole span from the first unit, %d weeks of it already behind", *got.WeeksToEstablish, got.Weeks)
	}
	if remaining != want || remaining <= 0 || int(remaining) >= *got.WeeksToEstablish {
		t.Fatalf("weeks_remaining = %v, want %v: %d effective units needed, %.1f held, %.2f a week (weeks_to_establish %d)", remaining, want, *got.UnitsToEstablish, got.EffectiveUnits, pace, *got.WeeksToEstablish)
	}
	// Once the projection is reached nothing is left.
	for i := range scores {
		scores[i].Z = new(3.0)
	}
	got = sleeveEvidence("sim", rpc.ScorecardStreamEntries, PrimaryHorizon, decisions, scores)
	if remaining, has := asMap(t, got)["weeks_remaining"].(float64); !has || remaining != 0 {
		t.Fatalf("past the projection: weeks_remaining = %v (served %v)", remaining, has)
	}
}

func deref(v *float64) float64 {
	if v == nil {
		return math.NaN()
	}
	return *v
}
