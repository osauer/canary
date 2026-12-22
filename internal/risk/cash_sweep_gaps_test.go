// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"math"
	"slices"
	"testing"
	"time"
)

// Every obligation names what is missing in a fixed order and carries an
// amount only when its evidence is complete.
func TestCashSweepOperationalObligationNamesItsGaps(t *testing.T) {
	const deadline, cover = "borrow_recall_deadline_unavailable", "cover_price_or_finite_gap_unavailable"
	asCall := func(in *CashSweepOperationalInput) {
		in.Positions = in.Positions[:1]
		in.Positions[0].Right, in.Positions[0].Deliverable.Right = "C", "C"
	}
	stock := func(in CashSweepOperationalInput, quantity float64) CashSweepFundingPosition {
		return CashSweepFundingPosition{ConID: 101, Symbol: "SYNTH", Currency: "USD", SecType: "STK", Quantity: quantity, Price: new(110.), PriceAt: in.AsOf.Add(-time.Second)}
	}
	for _, tc := range []struct {
		name  string
		alter func(*CashSweepOperationalInput)
		kind  string
		gross *float64
		gaps  []string
	}{
		{"short stock", func(in *CashSweepOperationalInput) {
			in.Positions = []CashSweepFundingPosition{stock(*in, -10)}
		}, "short_stock_cover", new(2200.), []string{deadline}},
		{"short stock without price", func(in *CashSweepOperationalInput) {
			in.Positions = []CashSweepFundingPosition{stock(*in, -10)}
			in.Positions[0].Price = nil
		}, "short_stock_cover", nil, []string{cover, deadline}},
		{"short stock overflow", func(in *CashSweepOperationalInput) {
			in.Positions = []CashSweepFundingPosition{stock(*in, -10)}
			in.Positions[0].Price = new(math.MaxFloat64)
		}, "short_stock_cover", nil, []string{deadline, "funding_arithmetic_invalid"}},
		{"short put without a deadline", func(in *CashSweepOperationalInput) {
			in.Positions = in.Positions[:1]
			in.Positions[0].Deliverable.EarliestSettlement = time.Time{}
		}, "short_option_assignment", new(50000.), []string{"assignment_settlement_deadline_unavailable"}},
		{"unknown right", func(in *CashSweepOperationalInput) {
			asCall(in)
			in.Positions[0].Right, in.Positions[0].Deliverable.Right = "X", "X"
		}, "short_option_assignment", nil, []string{"option_right_unavailable"}},
		{"call without its stock", asCall, "short_option_assignment", nil, []string{"settled_covered_shares_unavailable", "uncovered_call_funding_unavailable"}},
		{"covered call", func(in *CashSweepOperationalInput) {
			asCall(in)
			held := stock(*in, 500)
			held.SettledAvailableShares = new(500.)
			in.Positions = append(in.Positions, held)
		}, "short_option_assignment", new(0.), nil},
		{"call with unsettled stock", func(in *CashSweepOperationalInput) {
			asCall(in)
			in.Positions = append(in.Positions, stock(*in, 500))
		}, "short_option_assignment", new(110000.), []string{"settled_covered_shares_unavailable"}},
		{"call share overflow", func(in *CashSweepOperationalInput) {
			asCall(in)
			in.Positions[0].Deliverable.SharesPerContract = math.MaxFloat64
		}, "short_option_assignment", nil, []string{"deliverable_share_arithmetic_invalid"}},
		{"short bond", func(in *CashSweepOperationalInput) {
			in.Positions = []CashSweepFundingPosition{{ConID: 5, Currency: "USD", SecType: "BOND", Quantity: -1}}
		}, "unsupported_funding_exposure", nil, []string{"instrument_funding_model_unavailable"}},
		{"future", func(in *CashSweepOperationalInput) {
			in.Positions = []CashSweepFundingPosition{{ConID: 5, Currency: "USD", SecType: "FUT", Quantity: 1}}
		}, "unsupported_funding_exposure", nil, []string{"instrument_funding_model_unavailable"}},
	} {
		in := sweepObservationFixture()
		tc.alter(&in)
		out := ObserveCashSweepOperationalFunding(in)
		if out.State != "partial" || len(out.Obligations) != 1 {
			t.Errorf("%s: %+v", tc.name, out)
			continue
		}
		o := out.Obligations[0]
		if o.Kind != tc.kind || !slices.Equal(o.Gaps, tc.gaps) || (o.GrossPrincipal == nil) != (tc.gross == nil) || tc.gross != nil && *o.GrossPrincipal != *tc.gross {
			t.Errorf("%s: %+v", tc.name, o)
		}
		usd := out.Currencies[1]
		if usd.Currency != "USD" || (usd.GrossPrincipal == nil) != (len(tc.gaps) > 0) || tc.gross != nil && usd.KnownGrossComponents != *tc.gross {
			t.Errorf("%s: currency %+v", tc.name, usd)
		}
	}
}

// Long stock and bonds, and closed lines, owe nothing; an unusable scope or
// position stops the observation with no obligation listed.
func TestCashSweepOperationalScope(t *testing.T) {
	in := sweepObservationFixture()
	in.Positions = []CashSweepFundingPosition{{ConID: 1, Currency: "USD", SecType: "STK", Quantity: 1}, {ConID: 2, Currency: "GBP", SecType: "BILL", Quantity: 1}, {ConID: 3, Currency: "USD", SecType: "FUT"}}
	out := ObserveCashSweepOperationalFunding(in)
	if out.Obligations != nil || len(out.Currencies) != 3 || out.Currencies[1].Currency != "GBP" || out.Currencies[1].GrossPrincipal == nil || *out.Currencies[1].GrossPrincipal != 0 {
		t.Fatal(out)
	}
	for gap, spoil := range map[string]func(*CashSweepOperationalInput){
		"operational_source_scope_unavailable":      func(in *CashSweepOperationalInput) { in.Source, in.CoverageCreditMode = "guess", "guess" },
		"coverage_credit_mode_unavailable":          func(in *CashSweepOperationalInput) { in.CoverageCreditMode, in.Positions[0].ConID = "guess", 0 },
		"position_identity_or_quantity_unavailable": func(in *CashSweepOperationalInput) { in.Positions[1].Quantity = math.NaN() },
	} {
		in := sweepObservationFixture()
		spoil(&in)
		out := ObserveCashSweepOperationalFunding(in)
		if out.State != "unavailable" || out.Gaps[len(out.Gaps)-1] != gap || len(out.Gaps) != 5 || out.Currencies != nil || out.Obligations != nil {
			t.Errorf("%s: %+v", gap, out)
		}
	}
	overflow := sweepObservationFixture()
	overflow.Positions = nil
	for id := range 2 {
		overflow.Positions = append(overflow.Positions, CashSweepFundingPosition{ConID: id + 1, Currency: "USD", SecType: "STK", Quantity: -1, Price: new(math.MaxFloat64 / 2), PriceAt: overflow.AsOf})
	}
	usd := ObserveCashSweepOperationalFunding(overflow).Currencies[1]
	if usd.KnownGrossComponents != 0 || usd.GrossPrincipal != nil || !slices.Equal(usd.Gaps, []string{"borrow_recall_deadline_unavailable", "funding_arithmetic_invalid"}) {
		t.Fatal(usd)
	}
}

// A study with incomplete evidence names every gap and gives no figure.
func TestCashSweepCalibrationNamesEachGap(t *testing.T) {
	standing := []string{"assignment_exit_cash_timing_unreconciled", "scenario_acceptance_uncommissioned", "stressed_broker_margin_unavailable"}
	usd := func(in *CashSweepCalibrationInput) { in.Lines[0].Currency, in.FXAdversePct = "USD", new(10.) }
	option := func(in *CashSweepCalibrationInput) {
		l := &in.Lines[0]
		l.SecType, l.Right, l.ExerciseStyle, l.Spot, l.Strike, l.Expiry = "OPT", "P", "american", 100, 100, in.AsOf.AddDate(0, 3, 0)
		l.IV, l.RiskFreeRate, l.DividendYield, l.ExactVanillaDeliverable = new(.2), new(.02), new(0.), true
		in.VolShockPoints, in.RateShockBPS = new(.1), new(100.)
	}
	for _, tc := range []struct {
		name  string
		spoil func(*CashSweepCalibrationInput)
		gaps  []string
	}{
		{"source", func(in *CashSweepCalibrationInput) { in.Source = "guess" }, []string{"calibration_source_unavailable"}},
		{"live provenance", func(in *CashSweepCalibrationInput) {
			*in = liveSweepCalibrationFixture()
			in.CommonReadSessionVerified = false
		}, []string{"common_read_session_provenance_unavailable"}},
		{"sessions out of order", func(in *CashSweepCalibrationInput) { in.SessionEnds[0] = in.AsOf }, []string{"exchange_session_horizon_invalid"}},
		{"nav", func(in *CashSweepCalibrationInput) { in.ProtectedFloor = nil }, []string{"protected_nav_source_unavailable"}},
		{"assumptions", func(in *CashSweepCalibrationInput) { in.ExitParticipationPct = 0 }, []string{"approved_risk_assumptions_unavailable"}},
		{"duplicate line", func(in *CashSweepCalibrationInput) { in.Lines = append(in.Lines, in.Lines[0]) }, []string{"duplicate_or_missing_valuation_identity"}},
		{"mark", func(in *CashSweepCalibrationInput) { in.Lines[0].CurrentMark = math.NaN() }, []string{"valuation_identity_or_original_clock_unavailable"}},
		{"rate", func(in *CashSweepCalibrationInput) { usd(in); in.EURRates["USD"] = 0 }, []string{"native_cash_eur_valuation_unavailable", "native_eur_valuation_unavailable"}},
		{"currency shock", func(in *CashSweepCalibrationInput) { usd(in); in.FXAdversePct = new(100.) }, []string{"fx_shock_unreviewed"}},
		{"option inputs", func(in *CashSweepCalibrationInput) { option(in); in.RateShockBPS = nil }, []string{"option_deliverable_vol_rate_dividend_or_expiry_unavailable"}},
		{"option price", func(in *CashSweepCalibrationInput) { option(in); in.Lines[0].ExerciseStyle = "asian" }, []string{"option_repricing_unavailable"}},
		{"instrument", func(in *CashSweepCalibrationInput) { in.Lines[0].SecType = "BOND" }, []string{"finite_instrument_repricing_unavailable"}},
		{"exit spread", func(in *CashSweepCalibrationInput) { in.Lines[0].ExitSpreadUpper = new(1.) }, []string{"exit_volume_window_spread_fee_or_original_clock_unavailable"}},
		{"overflow", func(in *CashSweepCalibrationInput) { in.Lines[0].CurrentMark = math.MaxFloat64 }, []string{"calibration_arithmetic_invalid"}},
	} {
		in := sweepCalibrationFixture()
		tc.spoil(&in)
		want := append(slices.Clone(standing), tc.gaps...)
		slices.Sort(want)
		for _, s := range StudyCashSweepFiniteHorizons(in) {
			if s.State != "unavailable" || !slices.Equal(s.Gaps, want) || s.WorstLossEUR != nil || s.NAVAfterEUR != nil || s.ExitComplete != nil || s.ExitFrictionEUR != nil {
				t.Errorf("%s: %+v", tc.name, s)
			}
		}
	}
	// A short holding in another currency loses on the gap up and on that
	// currency's rise, and a closed line changes nothing.
	in := sweepCalibrationFixture()
	usd(&in)
	in.Lines[0].Quantity = -50
	in.Lines = append(in.Lines, CashSweepCalibrationLine{ConID: 102})
	in.TakeoverGapPct = 100
	for _, s := range StudyCashSweepFiniteHorizons(in) {
		if s.State != "study_complete" || math.Abs(*s.WorstLossEUR-5499.99) > 1e-9 || math.Abs(*s.ExitFrictionEUR-99.99) > 1e-9 {
			t.Fatalf("short currency exposure: loss %v friction %v state %+v", *s.WorstLossEUR, *s.ExitFrictionEUR, s)
		}
	}
}

// Two short calls on one stock with unknown settled shares are both uncovered
// for want of evidence, and both say so.
func TestCashSweepSecondCallAlsoNamesUnknownCover(t *testing.T) {
	in := sweepObservationFixture()
	in.Positions = in.Positions[:1]
	in.Positions[0].Right, in.Positions[0].Deliverable.Right = "C", "C"
	second, deliverable := in.Positions[0], *in.Positions[0].Deliverable
	second.ConID++
	deliverable.ConID++
	second.Deliverable = &deliverable
	in.Positions = append(in.Positions, second)
	out := ObserveCashSweepOperationalFunding(in)
	if len(out.Obligations) != 2 {
		t.Fatalf("%+v", out)
	}
	for _, o := range out.Obligations {
		if !slices.Contains(o.Gaps, "settled_covered_shares_unavailable") {
			t.Errorf("call %d: gaps %v do not name the unknown cover", o.ConID, o.Gaps)
		}
	}
}

// The same evidence names the same gap on every run.
func TestCashSweepCalibrationCashGapIsStable(t *testing.T) {
	in := CashSweepCalibrationInput{
		AsOf: time.Date(2026, 3, 2, 15, 0, 0, 0, time.UTC), CashReceiptAt: time.Date(2026, 3, 2, 14, 0, 0, 0, time.UTC),
		NativeCash: map[string]float64{"EUR": 1, "USD": 5, "GBP": math.NaN(), "JPY": 7, "CHF": 9},
		EURRates:   map[string]float64{"EUR": 1, "USD": .9, "GBP": 1.1, "JPY": .006, "CHF": 1},
	}
	_, first := sweepCalibrationCashLoss(in)
	for range 50 {
		if _, gaps := sweepCalibrationCashLoss(in); !slices.Equal(gaps, first) {
			t.Fatalf("gap changed between runs: %v, then %v", first, gaps)
		}
	}
}

func TestStockAddPolicyNamesTheSameBrokenKeyEveryTime(t *testing.T) {
	p := &StockAddPolicy{MaxStockPctNLV: new(-1.), MaxUnderlyingStockPctNLV: new(-1.)}
	first := p.validate().Error()
	for range 50 {
		if got := p.validate().Error(); got != first {
			t.Fatalf("error changed between runs: %q, then %q", first, got)
		}
	}
}
