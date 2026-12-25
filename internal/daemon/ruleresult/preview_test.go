// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ruleresult

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// `canary rules --symbol AAB` keeps the rule 1 offender of the issuer group
// AAB belongs to: rule 1 names the issuer, not the line.
func TestSymbolFilterKeepsTheIssuerGroupOfALine(t *testing.T) {
	res := &rpc.RulesResult{Rules: []risk.RuleRow{{ID: risk.RuleSingleNameExposure, Offenders: []risk.RuleOffender{
		{Symbol: "GroupA", Issuer: &risk.IssuerExposure{Issuer: "GroupA", Lines: []string{"AAA", "AAB"}}},
		{Symbol: "BBB", Issuer: &risk.IssuerExposure{Issuer: "BBB", Lines: []string{"BBB"}}},
	}}}}
	OnlySymbol(res, "AAB")
	if got := res.Rules[0].Offenders; len(got) != 1 || got[0].Symbol != "GroupA" {
		t.Fatalf("filtered offenders = %+v", got)
	}
}

// An opening order on an issuer at rule 1 warns with the issuer (a grouped
// line names its group) and that issuer's own band, and only when the order
// loses more at the issuer's worst price: a creditable protective put or a
// covered-call premium lowers the worst-case loss and does not warn.
func TestPreviewWarnsOnlyWhenTheOrderAddsToTheIssuersWorstCaseLoss(t *testing.T) {
	fall := -100.0
	asOf := time.Date(2026, 9, 26, 15, 0, 0, 0, time.UTC)
	res := &rpc.RulesResult{Enabled: true, Status: "ok", AsOf: asOf, Rules: []risk.RuleRow{{
		ID: risk.RuleSingleNameExposure, Number: 1, Status: risk.RuleStatusAct, Offenders: []risk.RuleOffender{
			{Symbol: "GroupA", Status: risk.RuleStatusAct, Observed: 45, Issuer: &risk.IssuerExposure{Issuer: "GroupA", Lines: []string{"AAA", "AAB"}, WorstMovePct: &fall}},
			{Symbol: "BBB", Status: risk.RuleStatusWatch, Observed: 35, Issuer: &risk.IssuerExposure{Issuer: "BBB", Lines: []string{"BBB"}, WorstMovePct: &fall}},
		}}}}
	open := rpc.OrderPositionImpact{Effect: "open"}
	warning := func(d rpc.OrderDraft) *rpc.DataWarning {
		for _, w := range PreviewWarnings(res, d, open) {
			if w.Code == "rule_"+risk.RuleSingleNameExposure {
				return &w
			}
		}
		return nil
	}
	stock := func(sym string) rpc.OrderDraft {
		return rpc.OrderDraft{Action: "BUY", Contract: rpc.ContractParams{Symbol: sym, SecType: "STK"}}
	}
	option := func(action, right string, days int) rpc.OrderDraft {
		return rpc.OrderDraft{Action: action, Contract: rpc.ContractParams{Symbol: "AAA", SecType: "OPT", Right: right, Expiry: asOf.AddDate(0, 0, days).Format("20060102")}}
	}
	if w := warning(stock("AAB")); w == nil || w.Severity != risk.RuleStatusAct || !strings.Contains(w.Message, "AAB (part of GroupA) is already at or above its rule 1 cap") {
		t.Fatalf("grouped line: %+v", w)
	}
	if w := warning(stock("BBB")); w == nil || w.Severity != risk.RuleStatusWatch || !strings.Contains(w.Message, "rule 1 watch level") {
		t.Fatalf("second offender at watch: %+v", w)
	}
	if w := warning(option("BUY", "P", 60)); w != nil {
		t.Fatalf("a creditable protective put warned: %+v", w)
	}
	if w := warning(option("BUY", "P", 5)); w == nil {
		t.Fatal("a put too short to be credited adds premium at risk and must warn")
	}
	if w := warning(option("SELL", "C", 30)); w != nil {
		t.Fatalf("a sold call keeps its premium at a fall and lowers the loss: %+v", w)
	}
	if w := warning(option("BUY", "C", 30)); w == nil {
		t.Fatal("a bought call loses its premium at a fall and must warn")
	}
	if w := warning(stock("CCC")); w != nil {
		t.Fatalf("an issuer under its levels warned: %+v", w)
	}
	unknown := *res
	unknown.Rules = []risk.RuleRow{res.Rules[0]}
	unknown.Rules[0].Offenders = []risk.RuleOffender{{Symbol: "AAA", Status: risk.RuleStatusAct, Issuer: &risk.IssuerExposure{Issuer: "AAA", Lines: []string{"AAA"}}}}
	if ws := PreviewWarnings(&unknown, option("SELL", "C", 30), open); len(ws) == 0 {
		t.Fatal("an unknown worst price must never exempt an order")
	}
}

// Rule 20 warns an option buy on a name it names (amendment 21): the buy
// adds premium into the print. Stock buys, sales, closes and other names
// stay quiet, and so does a pass or unknown row.
func TestPreviewWarnsOptionBuysInsideThePremiumFreeze(t *testing.T) {
	result := func(status string, offenders ...string) *rpc.RulesResult {
		row := risk.RuleRow{ID: risk.RuleEarningsPremiumFreeze, Number: 20, Title: "Premium at risk near earnings", Status: status}
		for _, sym := range offenders {
			row.Offenders = append(row.Offenders, risk.RuleOffender{Symbol: sym})
		}
		return &rpc.RulesResult{Enabled: true, Status: "ok", AsOf: time.Date(2026, 10, 27, 14, 0, 0, 0, time.UTC), Rules: []risk.RuleRow{row}}
	}
	option := func(action, sym string) rpc.OrderDraft {
		return rpc.OrderDraft{Action: action, Contract: rpc.ContractParams{Symbol: sym, SecType: "OPT", Right: "C", Expiry: "20261218", Strike: 40}}
	}
	stock := rpc.OrderDraft{Action: "BUY", Contract: rpc.ContractParams{Symbol: "AAA", SecType: "STK"}}
	open := rpc.OrderPositionImpact{Effect: "open"}
	code := "rule_" + risk.RuleEarningsPremiumFreeze

	w := previewCodes(PreviewWarnings(result(risk.RuleStatusAct, "AAA"), option("BUY", "AAA"), open))[code]
	if w.Severity != risk.RuleStatusAct || w.Scope != "rulebook" || !strings.Contains(w.Message, "AAA carries option premium at risk inside the pre-earnings window") ||
		!strings.Contains(w.Impact, "rule 20") {
		t.Fatalf("act warning = %+v", w)
	}
	for name, draft := range map[string]rpc.OrderDraft{"stock buy": stock, "sale": option("SELL", "AAA"), "other name": option("BUY", "BBB")} {
		if ws := PreviewWarnings(result(risk.RuleStatusAct, "AAA"), draft, open); len(ws) != 0 {
			t.Fatalf("%s warned: %+v", name, ws)
		}
	}
	if ws := PreviewWarnings(result(risk.RuleStatusAct, "AAA"), option("BUY", "AAA"), rpc.OrderPositionImpact{Effect: "close"}); len(ws) != 0 {
		t.Fatalf("a close warned: %+v", ws)
	}
	for _, status := range []string{risk.RuleStatusPass, risk.RuleStatusUnknown} {
		if ws := PreviewWarnings(result(status, "AAA"), option("BUY", "AAA"), open); len(ws) != 0 {
			t.Fatalf("rule 20 %s warned: %+v", status, ws)
		}
	}
}

// Rule 19 warns buys (amendment 19): while margin headroom is at watch or
// act, every buy, stock or option, call or put, carries an advisory
// rule_margin_headroom warning quoting the band its status rests on. A close
// or reduce stays exempt, and a pass or unknown row is quiet. Submit
// eligibility is untouched. Opening sales are covered below.
func TestPreviewWarnsBuysWhileMarginHeadroomIsLow(t *testing.T) {
	result := func(status string, observed, threshold float64) *rpc.RulesResult {
		return &rpc.RulesResult{Enabled: true, Status: "ok", AsOf: time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC), Rules: []risk.RuleRow{
			{ID: risk.RuleMarginHeadroom, Number: 19, Title: "Margin headroom", Status: status, Observed: new(observed), Threshold: new(threshold),
				WatchThreshold: new(30.0), ActThreshold: new(15.0)},
		}}
	}
	stock := rpc.OrderDraft{Action: "BUY", Contract: rpc.ContractParams{Symbol: "BBB", SecType: "STK"}}
	option := func(action, right string) rpc.OrderDraft {
		return rpc.OrderDraft{Action: action, Contract: rpc.ContractParams{Symbol: "SPY", SecType: "OPT", Right: right, Expiry: "20261218", Strike: 500}}
	}
	open := rpc.OrderPositionImpact{Effect: "open"}
	code := "rule_" + risk.RuleMarginHeadroom

	w := previewCodes(PreviewWarnings(result(risk.RuleStatusWatch, 22, 30), stock, open))[code]
	if w.Severity != risk.RuleStatusWatch || w.Scope != "rulebook" ||
		w.Message != "Excess liquidity is 22% of NLV, below the margin-headroom 30% watch level; a buy consumes margin, so this order shrinks the headroom further." ||
		!strings.Contains(w.Impact, "rule 19") || !strings.Contains(w.Impact, "submit eligibility is unaffected") {
		t.Fatalf("watch warning = %+v", w)
	}
	for _, draft := range []rpc.OrderDraft{option("BUY", "C"), option("BUY", "P")} {
		w := previewCodes(PreviewWarnings(result(risk.RuleStatusAct, 9, 15), draft, open))[code]
		if w.Severity != risk.RuleStatusAct || !strings.Contains(w.Message, "Excess liquidity is 9% of NLV, below the margin-headroom 15% act level") {
			t.Fatalf("act warning on %s %s = %+v", draft.Action, draft.Contract.Right, w)
		}
	}
	// An increase is not a close: it warns too.
	if w := previewCodes(PreviewWarnings(result(risk.RuleStatusWatch, 22, 30), stock, rpc.OrderPositionImpact{Effect: "increase"}))[code]; w.Code == "" {
		t.Fatal("a buy that increases a position did not warn")
	}
	for _, effect := range []string{"close", "reduce"} {
		if ws := PreviewWarnings(result(risk.RuleStatusAct, 9, 15), stock, rpc.OrderPositionImpact{Effect: effect}); len(ws) != 0 {
			t.Fatalf("%s warned: %+v", effect, ws)
		}
	}
	// "open" is a long opening; a sale never classifies as one, so it is quiet.
	if ws := PreviewWarnings(result(risk.RuleStatusAct, 9, 15), option("SELL", "C"), open); len(ws) != 0 {
		t.Fatalf("a sale classified open warned: %+v", ws)
	}
	for _, status := range []string{risk.RuleStatusPass, risk.RuleStatusUnknown, risk.RuleStatusNotEvaluated} {
		if ws := PreviewWarnings(result(status, 40, 30), stock, open); len(ws) != 0 {
			t.Fatalf("rule 19 %s warned: %+v", status, ws)
		}
	}
}

// Rule 19 warns opening sales (amendment 19 R4): while margin headroom is at
// watch or act, a SELL that opens or adds to a short stock or option position
// uses margin as a buy does and carries the same advisory warning, on the
// preview's own position-effect classification. A covered close or a reduce
// stays exempt, and so does a sale of any other security type.
func TestPreviewWarnsOpeningShortSalesWhileMarginHeadroomIsLow(t *testing.T) {
	result := func(status string, observed, threshold float64) *rpc.RulesResult {
		return &rpc.RulesResult{Enabled: true, Status: "ok", AsOf: time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC), Rules: []risk.RuleRow{
			{ID: risk.RuleMarginHeadroom, Number: 19, Title: "Margin headroom", Status: status, Observed: new(observed), Threshold: new(threshold),
				WatchThreshold: new(30.0), ActThreshold: new(15.0)},
		}}
	}
	put := rpc.OrderDraft{Action: "SELL", Contract: rpc.ContractParams{Symbol: "AAA", SecType: "OPT", Right: "P", Expiry: "20261218", Strike: 450}}
	call := rpc.OrderDraft{Action: "SELL", Contract: rpc.ContractParams{Symbol: "BBB", SecType: "OPT", Right: "C", Expiry: "20261218", Strike: 120}}
	stock := rpc.OrderDraft{Action: "SELL", Contract: rpc.ContractParams{Symbol: "BBB", SecType: "STK"}}
	code := "rule_" + risk.RuleMarginHeadroom
	const saleMessage = "Excess liquidity is 18% of NLV, below the margin-headroom 30% watch level; a sale that opens or adds to a short position consumes margin, so this order shrinks the headroom further."

	// An opening short put: no position before, a short one after.
	w := previewCodes(PreviewWarnings(result(risk.RuleStatusWatch, 18, 30), put, rpc.OrderPositionImpact{Before: 0, After: -1, Effect: rpc.OrderPositionEffectOpenShort}))[code]
	if w.Severity != risk.RuleStatusWatch || w.Scope != "rulebook" || w.Message != saleMessage ||
		!strings.Contains(w.Impact, "rule 19") || !strings.Contains(w.Impact, "submit eligibility is unaffected") {
		t.Fatalf("opening short put = %+v", w)
	}
	for name, c := range map[string]struct {
		draft  rpc.OrderDraft
		impact rpc.OrderPositionImpact
	}{
		"a larger short put":            {put, rpc.OrderPositionImpact{Before: -1, After: -3, Effect: rpc.OrderPositionEffectIncrease}},
		"a short stock opening":         {stock, rpc.OrderPositionImpact{Before: 0, After: -100, Effect: rpc.OrderPositionEffectOpenShort}},
		"a stock sale through to short": {stock, rpc.OrderPositionImpact{Before: 50, After: -50, Effect: rpc.OrderPositionEffectFlip}},
		"an ETF short opening": {rpc.OrderDraft{Action: "SELL", Contract: rpc.ContractParams{Symbol: "CCC", SecType: "ETF"}},
			rpc.OrderPositionImpact{Before: 0, After: -10, Effect: rpc.OrderPositionEffectOpenShort}},
		"a naked call": {call, rpc.OrderPositionImpact{Before: 0, After: -1, Effect: rpc.OrderPositionEffectOpenShort}},
	} {
		w := previewCodes(PreviewWarnings(result(risk.RuleStatusAct, 9, 15), c.draft, c.impact))[code]
		if w.Severity != risk.RuleStatusAct || !strings.Contains(w.Message, "below the margin-headroom 15% act level; a sale that opens or adds to a short position consumes margin") {
			t.Fatalf("%s: warning = %+v", name, w)
		}
	}
	// A sale that closes or reduces a long position, a covered close among
	// them, stays exempt; so do an unclassified sale and a sale of another
	// security type.
	for name, c := range map[string]struct {
		draft  rpc.OrderDraft
		impact rpc.OrderPositionImpact
	}{
		"a covered close of the stock": {stock, rpc.OrderPositionImpact{Before: 100, After: 0, Effect: rpc.OrderPositionEffectClose}},
		"a long stock reduced":         {stock, rpc.OrderPositionImpact{Before: 100, After: 40, Effect: rpc.OrderPositionEffectReduce}},
		"a long put sold to close":     {put, rpc.OrderPositionImpact{Before: 2, After: 0, Effect: rpc.OrderPositionEffectClose}},
		"an unclassified sale":         {put, rpc.OrderPositionImpact{}},
		"a bond sold short": {rpc.OrderDraft{Action: "SELL", Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "BOND"}},
			rpc.OrderPositionImpact{Before: 0, After: -1, Effect: rpc.OrderPositionEffectOpenShort}},
	} {
		if ws := PreviewWarnings(result(risk.RuleStatusAct, 9, 15), c.draft, c.impact); len(ws) != 0 {
			t.Fatalf("%s warned: %+v", name, ws)
		}
	}
	// A pass, unknown or off rule 19 is quiet for an opening sale too.
	for _, status := range []string{risk.RuleStatusPass, risk.RuleStatusUnknown, risk.RuleStatusNotEvaluated} {
		if ws := PreviewWarnings(result(status, 40, 30), put, rpc.OrderPositionImpact{Before: 0, After: -1, Effect: rpc.OrderPositionEffectOpenShort}); len(ws) != 0 {
			t.Fatalf("rule 19 %s warned an opening sale: %+v", status, ws)
		}
	}
}

// sellOnlyTestResult is a synthetic Rulebook result with rule 3 (premium
// budget) at watch and rule 15 (net exposure) at act on the long side.
func sellOnlyTestResult(netSide float64) *rpc.RulesResult {
	return &rpc.RulesResult{
		Enabled: true, Status: "ok", AsOf: time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC),
		SellOnly: risk.RuleSellOnly{Active: true, Rules: []string{risk.RuleCashSellOnly, risk.RuleNetExposure}},
		Rules: []risk.RuleRow{
			{ID: risk.RuleCashSellOnly, Number: 3, Title: "Premium budget", Status: risk.RuleStatusWatch, SellOnly: true,
				Observed: new(27.0), Threshold: new(25.0), WatchThreshold: new(25.0), ActThreshold: new(35.0), RegimeSet: risk.RegimeBucketCalm},
			{ID: risk.RuleNetExposure, Number: 15, Title: "Net market exposure", Status: risk.RuleStatusAct, SellOnly: true,
				Observed: new(120.0), Threshold: new(100.0), WatchThreshold: new(75.0), ActThreshold: new(100.0), RegimeSet: risk.RegimeBucketConfirmed,
				Offenders: []risk.RuleOffender{{Symbol: "AAA", Observed: netSide}}},
		},
	}
}

func previewCodes(ws []rpc.DataWarning) map[string]rpc.DataWarning {
	out := map[string]rpc.DataWarning{}
	for _, w := range ws {
		out[w.Code] = w
	}
	return out
}

// Rules 3 and 15 judge each order by what it adds: rule 3 warns a buy that
// adds option premium, never a stock buy; rule 15 warns an opening or adding
// order that moves net exposure further from zero on the side it flags, a
// sale included, and never one that brings it back. A close or reduce never
// warns; the warnings are advisory only.
func TestPreviewJudgesEachOrderByItsDirection(t *testing.T) {
	stock := func(action string) rpc.OrderDraft {
		return rpc.OrderDraft{Action: action, Contract: rpc.ContractParams{Symbol: "BBB", SecType: "STK"}}
	}
	option := func(action, right string) rpc.OrderDraft {
		return rpc.OrderDraft{Action: action, Contract: rpc.ContractParams{Symbol: "SPY", SecType: "OPT", Right: right, Expiry: "20261218", Strike: 500}}
	}
	open := rpc.OrderPositionImpact{Effect: "open"}
	warns := func(side float64, draft rpc.OrderDraft, position rpc.OrderPositionImpact) (budget, net rpc.DataWarning) {
		got := previewCodes(PreviewWarnings(sellOnlyTestResult(side), draft, position))
		return got["rule_"+risk.RuleCashSellOnly], got["rule_"+risk.RuleNetExposure]
	}

	budget, net := warns(120, option("BUY", "C"), open)
	if budget.Severity != risk.RuleStatusWatch || budget.Scope != "rulebook" ||
		budget.Message != "Option premium at risk is 27% of NLV, at or above the premium budget's 25% watch level; this option buy adds premium." {
		t.Fatalf("premium budget warning = %+v", budget)
	}
	if net.Severity != risk.RuleStatusAct || net.Message != "The book is net long 120% of NLV, at or above the net-exposure 100% act level; this order adds to the net long." ||
		!strings.Contains(net.Impact, "submit eligibility is unaffected") {
		t.Fatalf("net exposure warning = %+v", net)
	}

	for _, c := range []struct {
		name        string
		side        float64
		draft       rpc.OrderDraft
		budget, net bool
	}{
		{"stock buy on a net-long book", 120, stock("BUY"), false, true},
		{"stock buy on a net-short book", -120, stock("BUY"), false, false},
		{"short sale on a net-short book", -120, stock("SELL"), false, true},
		{"short sale on a net-long book", 120, stock("SELL"), false, false},
		{"put buy on a net-long book", 120, option("BUY", "P"), true, false},
		{"put buy on a net-short book", -120, option("BUY", "P"), true, true},
		{"call buy on a net-short book", -120, option("BUY", "C"), true, false},
		{"call sale on a net-short book", -120, option("SELL", "C"), false, true},
		{"put sale on a net-long book", 120, option("SELL", "P"), false, true},
		{"put sale on a net-short book", -120, option("SELL", "P"), false, false},
	} {
		budget, net := warns(c.side, c.draft, open)
		if (budget.Code != "") != c.budget || (net.Code != "") != c.net {
			t.Errorf("%s: premium warned %v (want %v), net warned %v (want %v)", c.name, budget.Code != "", c.budget, net.Code != "", c.net)
		}
	}
	if _, net := warns(-120, stock("SELL"), open); !strings.HasSuffix(net.Message, "this order adds to the net short.") {
		t.Fatalf("short-side wording = %q", net.Message)
	}

	for _, effect := range []string{"close", "reduce"} {
		for _, draft := range []rpc.OrderDraft{stock("SELL"), option("BUY", "P"), option("SELL", "C")} {
			if ws := PreviewWarnings(sellOnlyTestResult(-120), draft, rpc.OrderPositionImpact{Effect: effect}); len(ws) != 0 {
				t.Fatalf("%s %s warned: %+v", effect, draft.Action, ws)
			}
		}
	}
	quiet := sellOnlyTestResult(120)
	quiet.Rules[1].Status = risk.RuleStatusPass
	if got := previewCodes(PreviewWarnings(quiet, stock("BUY"), open)); got["rule_"+risk.RuleNetExposure].Code != "" {
		t.Fatalf("rule 15 below watch warned: %+v", got)
	}
}

// The cached result is shared with every reader: its sell-only rules are a
// copy, not the canonical slice.
func TestCloneRulesResultCopiesTheSellOnlyFact(t *testing.T) {
	in := sellOnlyTestResult(120)
	out := Clone(in)
	out.SellOnly.Rules[0] = "mutated"
	if !out.SellOnly.Active || in.SellOnly.Rules[0] != risk.RuleCashSellOnly || !slices.Equal(in.SellOnly.Rules, []string{risk.RuleCashSellOnly, risk.RuleNetExposure}) {
		t.Fatalf("clone shares the sell-only rules: %+v", in.SellOnly)
	}
}

// Rule 15 measures equity and option exposure only; a bill or bond never
// enters it, so buying one does not add to the side it flags, and it adds
// no option premium for rule 3 either.
func TestPreviewDoesNotCountABondBuyAsNetExposure(t *testing.T) {
	open := rpc.OrderPositionImpact{Effect: "open"}
	for _, secType := range []string{"BOND", "BILL"} {
		bond := rpc.OrderDraft{Action: "BUY", Contract: rpc.ContractParams{Symbol: "SYNB", SecType: secType}}
		got := previewCodes(PreviewWarnings(sellOnlyTestResult(120), bond, open))
		if got["rule_"+risk.RuleNetExposure].Code != "" || got["rule_"+risk.RuleCashSellOnly].Code != "" {
			t.Fatalf("%s buy warnings = %+v", secType, got)
		}
	}
}
