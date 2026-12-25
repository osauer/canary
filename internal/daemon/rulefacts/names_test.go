// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestRulesEarningsSourceHealthQuietsUnentitledProvider(t *testing.T) {
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	failedAt := now.Add(-2 * time.Hour)
	unentitled := &rpc.SourceFailure{Code: rpc.SourceFailureNotEntitled, Stage: rpc.SourceFailureStageWSHMetadata, FailedAt: failedAt, Retryable: false}
	transport := &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStageWSHContractResolve, FailedAt: failedAt.Add(-time.Hour), Retryable: true}
	rejected := &rpc.SourceFailure{Code: rpc.SourceFailureProtocolRejected, Stage: rpc.SourceFailureStageWSHDecode, FailedAt: failedAt.Add(-2 * time.Hour), Retryable: false}
	// Left from when the name still reported; no provider is asked about it
	// any more. It is the newest failure here, so it would lead the source.
	elapsed := &rpc.SourceFailure{Code: rpc.SourceFailureTimeout, Stage: rpc.SourceFailureStageWSHEvent, FailedAt: failedAt.Add(time.Hour), Retryable: true}

	infos := []rpc.EarningsInfo{
		{Symbol: "SPY", Status: rpc.EarningsStatusNotApplicable, Providers: []rpc.EarningsProviderInfo{
			{Provider: "ibkr_wsh", Status: rpc.EarningsStatusTransportFailure, LastFailure: unentitled},
		}},
		{Symbol: "SYNTHQ", Status: rpc.EarningsStatusTerminalNonReporting, Providers: []rpc.EarningsProviderInfo{
			{Provider: "ibkr_wsh", Status: rpc.EarningsStatusTransportFailure, LastFailure: elapsed},
		}},
		{Symbol: "BBB", Status: rpc.EarningsStatusDate, Providers: []rpc.EarningsProviderInfo{
			{Provider: "ibkr_wsh", Status: rpc.EarningsStatusTransportFailure, LastFailure: transport},
		}},
		{Symbol: "AAA", Status: rpc.EarningsStatusDate, Providers: []rpc.EarningsProviderInfo{
			{Provider: "ibkr_wsh", Status: rpc.EarningsStatusTransportFailure, LastFailure: rejected},
		}},
	}
	health, degraded := EarningsHealth(infos, now)
	if degraded {
		t.Fatalf("resolved symbols must not degrade earnings health: %+v", health)
	}
	notes := strings.Join(health.Notes, "\n")
	if strings.Contains(notes, "not_entitled") {
		t.Errorf("permanently-unentitled provider must not surface a retained-issue note: %q", notes)
	}
	if !strings.Contains(notes, "source=ibkr_wsh code=transport_failed stage=wsh_contract_resolve retry=scheduled") {
		t.Errorf("retryable failure lost its retained-issue note: %q", notes)
	}
	if !strings.Contains(notes, "code=protocol_rejected stage=wsh_decode retry=daily") {
		t.Errorf("non-retryable failure must disclose the daily cadence, not retry=scheduled: %q", notes)
	}
	if strings.Contains(notes, "code=timeout") || health.LastFailure == nil || health.LastFailure.Code != rpc.SourceFailureTransportFailed {
		t.Errorf("a name with no earnings to expect must not report an old provider failure: notes %q, last failure %+v", notes, health.LastFailure)
	}
}

func TestRulebookEconomicNamesNeutralizesOnlyVerifiedTerminalStock(t *testing.T) {
	terminal := risk.NameInput{
		Symbol: "CANCELLED", StockConID: 101, StockSecType: "STK", UnderlyingSecType: "STK",
		ExposureBase: 9_999, MarketValueBase: 9_999, HasStockLeg: true,
	}
	active := risk.NameInput{Symbol: "ACTIVE", ExposureBase: 10_000, ExposureBaseComplete: true, HasStockLeg: true}
	earnings := map[string]risk.EarningsInput{
		"CANCELLED": {TerminalNonReporting: true, Source: "verified_terminal", Reason: "equity_interests_cancelled"},
	}

	projected := EconomicNames([]risk.NameInput{terminal, active}, earnings)
	if got := projected[0]; got.Symbol != terminal.Symbol || got.StockConID != terminal.StockConID || got.StockSecType != terminal.StockSecType || !got.ExposureBaseComplete || got.ExposureBase != 0 || got.MarketValueBase != 0 || got.HasStockLeg || len(got.Legs) != 0 {
		t.Fatalf("terminal projection=%+v", got)
	}
	if got := projected[1]; got.Symbol != active.Symbol || got.ExposureBase != active.ExposureBase || got.ExposureBaseComplete != active.ExposureBaseComplete || got.HasStockLeg != active.HasStockLeg {
		t.Fatalf("active name changed: got=%+v want=%+v", got, active)
	}

	nlv := 100_000.0
	eval := risk.EvaluateRulebook(risk.RuleInputs{
		Positions: risk.SourceState{Healthy: true}, Account: risk.SourceState{Healthy: true}, NLVBase: &nlv,
		Names: projected, Earnings: earnings,
	}, risk.DefaultRulebookPolicy())
	if got := eval.Rows[11]; got.Status == risk.RuleStatusUnknown {
		t.Fatalf("verified terminal stock still poisoned hedge integrity: %+v", got)
	}
	for _, index := range []int{5, 6, 7} {
		if len(eval.Rows[index].Exempt) != 1 || eval.Rows[index].Exempt[0].Symbol != terminal.Symbol {
			t.Fatalf("rule %d lost terminal exemption: %+v", index+1, eval.Rows[index])
		}
	}

	unverified := EconomicNames([]risk.NameInput{terminal}, map[string]risk.EarningsInput{})
	if unverified[0].ExposureBase != terminal.ExposureBase || unverified[0].ExposureBaseComplete {
		t.Fatalf("unverified terminal candidate was neutralized: %+v", unverified[0])
	}
	failedClosed := risk.EvaluateRulebook(risk.RuleInputs{
		Positions: risk.SourceState{Healthy: true}, Account: risk.SourceState{Healthy: true}, NLVBase: &nlv,
		Names: unverified,
	}, risk.DefaultRulebookPolicy())
	if got := failedClosed.Rows[11]; got.Status != risk.RuleStatusUnknown {
		t.Fatalf("unverified candidate did not fail closed: %+v", got)
	}
}

// Rule 1 values every held share of a symbol: the flat stock rows are summed
// at a share-weighted mark with their common FX rate, and rows whose rates
// disagree leave the line unmeasured rather than guessed. Option gamma rides
// along for rule 16.
func TestMapRuleNamesSumsStockRowsForTheIssuerMeasure(t *testing.T) {
	gamma := 0.02
	a1 := rpc.PositionView{Symbol: "AAA", SecType: "STK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 50, Multiplier: 1, FXRate: new(0.9)}
	a2 := rpc.PositionView{Symbol: "AAA", SecType: "STK", ConID: 2, Currency: "USD", Quantity: 50, Mark: 56, Multiplier: 1, FXRate: new(0.9)}
	b1 := rpc.PositionView{Symbol: "BBB", SecType: "STK", ConID: 3, Currency: "USD", Quantity: 10, Mark: 20, Multiplier: 1, FXRate: new(0.9)}
	b2 := rpc.PositionView{Symbol: "BBB", SecType: "STK", ConID: 4, Currency: "CAD", Quantity: 10, Mark: 20, Multiplier: 1, FXRate: new(0.7)}
	opt := rpc.PositionView{Symbol: "AAA", SecType: "OPT", ConID: 5, Currency: "USD", Quantity: 1, Multiplier: 100, Mark: 2, Right: "C", Strike: 60, Expiry: "20261218", Gamma: &gamma}
	pos := &rpc.PositionsResult{
		Stocks:  []rpc.PositionView{a1, a2, b1, b2},
		Options: []rpc.PositionView{opt},
		ByUnderlying: []rpc.PositionGroup{
			{Underlying: "AAA", Stock: &a2, Options: []rpc.PositionView{opt}},
			{Underlying: "BBB", Stock: &b2},
		},
	}
	names := Names(pos, risk.DefaultRulebookPolicy(), "EUR")
	if len(names) != 2 {
		t.Fatalf("names = %+v", names)
	}
	aaa, bbb := names[0], names[1]
	if aaa.StockQuantity != 150 || aaa.StockMark != 52 || aaa.StockFXToBase == nil || *aaa.StockFXToBase != 0.9 {
		t.Fatalf("AAA line = qty %v mark %v fx %v, want 150 at 52 × 0.9", aaa.StockQuantity, aaa.StockMark, aaa.StockFXToBase)
	}
	if len(aaa.Legs) != 1 || aaa.Legs[0].Gamma == nil || *aaa.Legs[0].Gamma != gamma {
		t.Fatalf("option gamma not carried: %+v", aaa.Legs)
	}
	if bbb.StockQuantity != 20 || bbb.StockFXToBase != nil {
		t.Fatalf("BBB rows in two currencies must leave the line unmeasured: qty %v fx %v", bbb.StockQuantity, bbb.StockFXToBase)
	}
}

// Only a US listing in USD may be looked up by its US ticker.
func TestRulebookUSListed(t *testing.T) {
	stock := func(currency, venue string) rpc.PositionGroup {
		return rpc.PositionGroup{Stock: &rpc.PositionView{SecType: "STK", Currency: currency, PrimaryExch: venue}}
	}
	for name, tc := range map[string]struct {
		group rpc.PositionGroup
		want  bool
	}{
		"nasdaq":              {stock("USD", "NASDAQ"), true},
		"venue not named":     {stock("USD", ""), true},
		"xetra":               {stock("EUR", "IBIS"), false},
		"dollar line, London": {stock("USD", "LSE"), false},
		"US option only":      {rpc.PositionGroup{Options: []rpc.PositionView{{SecType: "OPT", Currency: "USD"}}}, true},
		"euro option only":    {rpc.PositionGroup{Options: []rpc.PositionView{{SecType: "OPT", Currency: "EUR"}}}, false},
		"empty":               {rpc.PositionGroup{}, false},
	} {
		if got := usListed(tc.group); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The Rulebook's legs carry each option's listed class, which the pair rules
// compare: a sold option of another class caps nothing.
func TestRuleLegsCarryTheTradingClass(t *testing.T) {
	weekly := rpc.PositionView{Symbol: "IDX", SecType: "OPT", ConID: 5, Currency: "USD", Quantity: 1, Multiplier: 100, Mark: 2, Right: "P", Strike: 520, Expiry: "20261218", TradingClass: "IDXW"}
	monthly := weekly
	monthly.ConID, monthly.Quantity, monthly.Strike, monthly.TradingClass = 6, -1, 470, "IDX"
	pos := &rpc.PositionsResult{Options: []rpc.PositionView{weekly, monthly},
		ByUnderlying: []rpc.PositionGroup{{Underlying: "IDX", Options: []rpc.PositionView{weekly, monthly}}}}
	names := Names(pos, risk.DefaultRulebookPolicy(), "USD")
	if len(names) != 1 || len(names[0].Legs) != 2 {
		t.Fatalf("names = %+v", names)
	}
	got := map[string]bool{}
	for _, l := range names[0].Legs {
		got[l.TradingClass] = true
	}
	if !got["IDXW"] || !got["IDX"] {
		t.Fatalf("leg classes = %v, want IDXW and IDX", got)
	}
}
