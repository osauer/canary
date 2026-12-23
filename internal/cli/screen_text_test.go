// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func assertScreen(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("screen changed\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func syntheticCapitalResult(at time.Time) rpc.RiskPolicyResult {
	return rpc.RiskPolicyResult{
		AsOf: at, Status: "active", Path: "/synthetic/risk-policy.toml", PolicyID: "synthetic", PolicyVersion: 4,
		PolicyFingerprint: &rpc.Fingerprint{Key: "sha256:0123456789abcdef"}, Message: "one note",
		InputHealth: []rpc.SourceHealth{{Source: "account", Status: "ok"}, {Source: "statement", Status: "stale", Notes: []string{"old", "late"}}},
		Capital: rpc.CapitalStateReport{Tier: risk.CapitalTierBlock, BaseCurrency: "EUR", EquityBase: new(1000.5), EquityAsOf: at, EquityStale: true, EffectiveRiskCapitalBase: new(200.0), AdjustedPeakBase: new(1100.0),
			DeclaredCumFlowsBase: new(10.0), StatementCumFlowsBase: new(20.0), FlowSource: "statement", DrawdownBase: new(99.5), ConsumedPct: new(49.75), BlockLatched: true, LatchedAt: at,
			LastReconciledAt: at, LastReconcileReportID: "r1", LastReconcileSource: rpc.ReconcileSourceAutomatic, Reasons: []string{"first reason"}},
		Limits:          []risk.ConstitutionLimit{{Key: "drawdown.warn_consumed_pct", Value: "15%"}, {Key: "drawdown.block_consumed_pct", Value: "30%"}},
		OrderLimits:     &risk.OrderLimitsInForce{Complete: true, Summary: "EUR 500 an order"},
		Unapproved:      []string{"override.max_duration_hours"},
		Overrides:       []rpc.OverrideRecord{{ID: "o1", Control: "drawdown", Active: true, ExpiresAt: at, Reason: "test"}, {ID: "o2", Control: "recon", Reason: "gone"}},
		SignoffRequired: true,
		Inventory: []rpc.PolicyPinStatus{
			{Policy: "rulebook", Status: "match", LiveID: "rb", LiveVersion: "2"},
			{Policy: "protection", Status: "drift", PinnedID: "p", PinnedVersion: "1", LiveID: "p", LiveVersion: "2"},
			{Policy: "stress", Status: "unpinned", LiveID: "s", LiveVersion: "v1"},
			{Policy: "other", Status: "unavailable"}},
	}
}

func TestPolicyShowPrintsTheCapitalState(t *testing.T) {
	at := time.Date(2026, 10, 2, 15, 4, 0, 0, time.UTC)
	stamp := at.Local().Format("2006-01-02 15:04")
	res := syntheticCapitalResult(at)
	brake := "  RISK BRAKE ENGAGED since " + stamp + " — it stays on until you release it: `canary policy reset-drawdown --reason \"...\"`\n"
	want := "Risk constitution — " + at.Local().Format("2006-01-02 15:04 MST") + "  status active\n" +
		"  policy synthetic v4  sha256:0123456789ab…  (/synthetic/risk-policy.toml)\n" +
		"  note: one note\n" +
		"  input statement   stale old; late\n" +
		"\nCapital: BLOCK LINE CROSSED — risk-adding orders are refused; reducing, closing, cancelling and hedging stay open\n" +
		"  account equity             1000.50 EUR  last seen " + stamp + "  [STALE]\n" +
		"  money at risk (max)         200.00 EUR  the lower of your declared risk capital and what sits above the protected floor\n" +
		"  high-water mark            1100.00 EUR  best equity so far, corrected for deposits and withdrawals\n" +
		"  cumulative flows    declared          10.00 EUR  statement-authoritative          20.00 EUR  (using statement)\n" +
		"  loss from the mark           99.50 EUR  = 49.8% of your declared risk capital  (warn at 15%, block at 30%)\n" +
		brake +
		"  ledger check        verified against broker statements " + stamp + " (report r1, automatic)\n" +
		"  (first reason)\n" +
		"\nOrder cap in force: EUR 500 an order\n" +
		"\nWaiting on your decisions — these keys are absent from the policy file, so the controls that need them stay off:\n" +
		"  • override.max_duration_hours\n" +
		"\nTemporary exceptions you granted:\n" +
		"  o1  drawdown (active until " + stamp + ") — test\n" +
		"  o2  recon (expired) — gone\n" +
		"\nOther policies on this system, compared with the versions you approved this constitution against:\n" +
		"  rulebook   unchanged since approval (rb v2)\n" +
		"  protection CHANGED since approval: was p v1, now p v2 — review it, then update [inventory] in the policy file\n" +
		"  stress     not recorded at approval time (currently s v1) — add it under [inventory] to be told when it changes\n" +
		"  other      unavailable\n" +
		"\nEverything in force, with meanings: canary policy show --explain\n"
	assertScreen(t, runPolicyShowFor(t, res), want)

	for name, alter := range map[string]func(*rpc.RiskPolicyResult){
		" (provisional) since " + stamp + " — waiting for the broker statement that covers the latch day: a confirmed withdrawal releases it automatically; a trading loss makes it permanent until you release it\n": func(r *rpc.RiskPolicyResult) {
			r.Capital.LatchProvisional = true
		},
		" (provisional) since " + stamp + " — waiting for the broker statement that covers the latch day: a confirmed withdrawal releases it automatically; verified current recovery below the block threshold also releases it without resetting the peak\n": func(r *rpc.RiskPolicyResult) {
			r.Capital.LatchProvisional = true
			r.Limits = append(r.Limits, risk.ConstitutionLimit{Key: "drawdown.release", Value: risk.DrawdownReleaseAutomatic})
		},
		" since " + stamp + " — fresh verified drawdown below the block threshold releases it automatically; the peak is preserved\n": func(r *rpc.RiskPolicyResult) {
			r.Limits = append(r.Limits, risk.ConstitutionLimit{Key: "drawdown.release", Value: risk.DrawdownReleaseAutomatic})
		},
	} {
		res := syntheticCapitalResult(at)
		alter(&res)
		assertScreen(t, runPolicyShowFor(t, res), strings.Replace(want, brake, "  RISK BRAKE ENGAGED"+name, 1))
	}

	res.SignoffRequired, res.OrderLimits.Complete = false, false
	screen := runPolicyShowFor(t, res)
	if _, pins, ok := strings.Cut(screen, "\nOther policies"); !ok || !strings.Contains(screen, "\nOrder limits: EUR 500 an order\n") {
		t.Fatalf("screen:\n%s", screen)
	} else {
		assertScreen(t, pins, " on this system (informational — sign-off is not required):\n"+
			"  rulebook   unchanged since pinning (rb v2)\n"+
			"  protection changed since pinning: was p v1, now p v2\n"+
			"  stress     not pinned (currently s v1)\n"+
			"  other      unavailable\n"+
			"\nEverything in force, with meanings: canary policy show --explain\n")
	}
	res.Inventory = res.Inventory[:3]
	if screen := runPolicyShowFor(t, res); strings.Contains(screen, "Other policies") {
		t.Fatalf("unrequired pins shown:\n%s", screen)
	}
}

func TestRulesTextPrintsEveryPart(t *testing.T) {
	t.Setenv("COLUMNS", "")
	at := time.Date(2026, 10, 2, 15, 4, 0, 0, time.UTC)
	offenders := make([]risk.RuleOffender, 7)
	for i := range offenders {
		offenders[i].Symbol = "SYN" + string(rune('A'+i))
	}
	exempt := append([]risk.RuleOffender(nil), offenders...)
	exempt[0].Leg, exempt[0].Note = "SYNA 100P", "hedge"
	res := &rpc.RulesResult{Enabled: true, AsOf: at, PolicyID: "own", PolicyVersion: 3, Status: "degraded",
		PolicyStatus: &rpc.RulebookPolicyStatus{Status: "error", Source: "file", Message: "unreadable"},
		SellOnly:     risk.RuleSellOnly{Active: true, Rules: []string{"size", "gone"}},
		InputHealth:  []rpc.SourceHealth{{Source: "positions", Status: "stale", Notes: []string{"a", "b"}}, {Source: "earnings", Status: "ok", Notes: []string{"two dates"}}, {Source: "regime_stage", Status: "ok", AsOf: at}},
		Rules: []risk.RuleRow{
			{ID: "size", Number: 1, Title: "Size", Status: risk.RuleStatusAct, Evidence: "evidence", Offenders: offenders, Exempt: exempt, RegimeSet: "calm", Notes: []string{"thresholds: calm", "plain"}},
			{ID: "passes", Number: 2, Title: "Passes", Status: risk.RuleStatusPass},
			{ID: "off", Number: 3, Title: "Off", Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonRuleOff},
			{ID: "clusters", Number: 4, Title: "Clusters", Status: risk.RuleStatusNotEvaluated, Reason: risk.RuleReasonNoClusters},
		},
		BreachCounts: map[string]int{risk.RuleStatusAct: 1, risk.RuleStatusPass: 1, risk.RuleStatusNotEvaluated: 2},
		Earnings: []rpc.EarningsInfo{
			{Symbol: "ETF", Status: rpc.EarningsStatusNotApplicable, Source: "security_type", SecurityType: "ETF"},
			{Symbol: "NON", Status: rpc.EarningsStatusNotApplicable},
			{Symbol: "OLD", Status: rpc.EarningsStatusTerminalNonReporting, Terminal: &rpc.EarningsTerminalInfo{RevalidateAfter: at}},
			{Symbol: "UNK", Source: "unknown", Providers: []rpc.EarningsProviderInfo{{Provider: "ibkr_wsh", LastFailure: &rpc.SourceFailure{Code: rpc.SourceFailureNotEntitled, Stage: rpc.SourceFailureStageWSHEvent}}}},
			{Symbol: "FINE", Status: rpc.EarningsStatusDate}},
	}
	var out bytes.Buffer
	renderRulesText(&Env{Stdout: &out}, &out, res, false)
	assertScreen(t, out.String(), strings.ReplaceAll(rulesEveryPartScreen, "LOCAL", at.Local().Format("2 Jan 15:04 MST")))

	out.Reset()
	renderRulesText(&Env{Stdout: &out}, &out, &rpc.RulesResult{}, false)
	assertScreen(t, out.String(), "Trading rulebook is disabled (features.rulebook.enabled=false).\n")
	for want, counts := range map[string]map[string]int{
		"All 1 rules pass. Rerun with --all to see the full checklist.\n\n0 act, 0 watch, 0 unknown, 0 info, 1 pass\n":                            {risk.RuleStatusPass: 1},
		"2 rules were not evaluated; rerun with --all to see the full checklist.\n\n0 act, 0 watch, 0 unknown, 0 info, 0 pass, 2 not evaluated\n": {risk.RuleStatusNotEvaluated: 2},
	} {
		out.Reset()
		renderRulesText(&Env{Stdout: &out}, &out, &rpc.RulesResult{Enabled: true, Rules: res.Rules[1:2], BreachCounts: counts}, false)
		_, body, _ := strings.Cut(out.String(), "\n\n")
		assertScreen(t, body, want)
	}
}

const rulesEveryPartScreen = `Trading rulebook · LOCAL · policy own v3 (your file) · status degraded
  holds      rule 1 size and gone at watch or act: orders that add to them are held (advisory)
  policy    error: unreadable
  input positions stale a; b
  input earnings  ok (informational) two dates

ACT    1  Size  size
          evidence
          • SYNA
          • SYNB
          • SYNC
          • SYND
          • SYNE
          … 2 more
          exempt: SYNA 100P — hedge
          exempt: SYNB
          exempt: SYNC
          exempt: SYND
          exempt: SYNE
          … 2 more exemptions
          Thresholds: calm set · stage as of LOCAL
          (plain)
--        rule 3 is turned off in the Rulebook policy; rule 4 has no clusters declared to test (--all lists them)

1 act, 0 watch, 0 unknown, 0 info, 1 pass, 2 not evaluated
Earnings not applicable: OLD (terminal/non-reporting; review by 2026-10-02) — exact-contract evidence and provenance are available in --json.
Issuer earnings not applicable: NON (broker-proven nonissuer) — exact broker identity is available in --json without exposing the contract identifier.
Issuer earnings not applicable by security type: ETF (etf).
Earnings unresolved: UNK (not checked yet) — rules 6-8 and 20 stay unknown, never pass.
Earnings source notice: the optional Wall Street Horizon earnings feed is unavailable because this account lacks the WSH research subscription. Nasdaq remains active; names without a usable date stay unknown, never pass.
`

// A reduce request with several mistakes is refused for the first one, and
// nothing reaches the daemon.
func TestProposalsReduceRefusesBeforeCalling(t *testing.T) {
	const (
		adaptive  = "--adaptive-priority must be Normal, Patient, Urgent or none"
		preview   = "--preview-token and --request-ref go with --submit; a preview mints the token"
		carries   = "the token carries the holding, size and algorithm; drop SYMBOL, --percent, --con-id, --include-hedges and --adaptive-priority"
		one       = "one holding takes one --preview-token; --portfolio takes one per leg"
		proposal  = "--proposal goes with --portfolio --plan alone; the proposals carry their own size"
		hedge     = "--mode hedge goes with --portfolio alone (and --plan to price it only); the hedge is sized to neutral, and its preview's token is placed with --portfolio --submit --preview-token TOKEN"
		percent   = "--percent must be between 1 and 100 (the app offers 25/50/75/100)"
		portfolio = "--mode, --sector, --min-beta and --plan go with --portfolio"
		plan      = "--plan only sizes the sweep; drop --submit"
		usage     = "usage is `canary proposals reduce [SYMBOL] --percent N [--con-id ID] [--include-hedges] [--adaptive-priority P] [--submit [--preview-token TOKEN] [--request-ref REF]]`"
		target    = "provide a SYMBOL or --con-id (or --portfolio for the whole book)"
	)
	for _, tc := range []struct{ args, want string }{
		{"SYN --adaptive-priority fast --preview-token a", ": " + adaptive},
		{"SYN --preview-token a", ": " + preview},
		{"SYN --percent 50 --request-ref r", ": " + preview},
		{"SYN --submit --preview-token a --preview-token b", ": " + carries},
		{"--submit --preview-token a --percent 50", ": " + carries},
		{"--submit --preview-token a --preview-token b --mode net", ": " + one},
		{"--submit --preview-token a --mode net", ": " + portfolio},
		{"--proposal k --mode hedge", ": " + proposal},
		{"--portfolio --plan --proposal k --percent 5", ": " + proposal},
		{"--mode hedge", ": " + hedge},
		{"--portfolio --mode HEDGE --percent 5 --include-hedges", ": " + hedge},
		{"SYN --percent 101 --mode net", ": " + percent},
		{"SYN --percent 50 --plan", ": " + portfolio},
		{"SYN --portfolio --percent 50 --include-hedges", " --portfolio never selects a locked holding (canary locks) and, in net mode, nothing opposite the net direction; --include-hedges has no effect here, drop it"},
		{"SYN --portfolio --percent 50 --plan --submit", " --portfolio sweeps the whole book; do not pass SYMBOL or --con-id"},
		{"--portfolio --percent 50 --plan --submit", ": " + plan},
		{"SYN SYM --percent 50", ": " + usage},
		{"--percent 50", ": " + target},
	} {
		var stdout, stderr bytes.Buffer
		conn := &riskReadConn{}
		env := &Env{Conn: conn, Stdout: &stdout, Stderr: &stderr}
		code := Run(t.Context(), env, "proposals", append([]string{"reduce"}, strings.Fields(tc.args)...))
		if code != 1 || !strings.HasSuffix(stderr.String(), "proposals reduce"+tc.want+"\n") || stdout.Len() != 0 || len(conn.calls) != 0 {
			t.Errorf("%s: exit %d calls %v\n%s", tc.args, code, conn.calls, stderr.String())
		}
	}
}

func TestReducePortfolioTextPrintsEveryPart(t *testing.T) {
	t.Setenv("COLUMNS", "80")
	res := rpc.TradeProposalReducePortfolioResult{Mode: rpc.ReduceModeAll, Percent: 25, BaseCurrency: "USD", LegCount: 2, EligibleCount: 1, BlockedCount: 1,
		TradeCostUnknown: "no quotes", NetDeltaIncomplete: true, FXIncomplete: true, TotalNotional: 5000, RequestRef: "ref-1", Replayed: true,
		Legs: []rpc.TradeProposalReduceLeg{
			{Symbol: "SYNA", Action: "SELL", ReduceQuantity: 5, Placed: true, OrderRef: "order-1"},
			{Symbol: "SYNB"}},
	}
	res.PlanLossMeasure.LossMeasureUnknown = "no prices"
	var out bytes.Buffer
	renderProposalReducePortfolioText(&Env{Stdout: &out}, &res, true)
	assertScreen(t, out.String(), reducePortfolioEveryPartScreen)
}

const reducePortfolioEveryPartScreen = `
Portfolio Reduce Submit  accepted=false
Percent        25% of every unlocked line
Loss measure   unknown: no prices
Trading cost   unknown: no quotes
Legs           1 placed · 1 blocked of 2
Note           net delta is a partial-book estimate; some positions had no
               computable delta
Total notional $ 5,000.00 [fx incomplete]
Request ref    ref-1
Replayed       true (idempotent retry; nothing placed)
  SELL 5 SYNA  [placed]
  order ref    order-1
  SYNB  [blocked]

`

func TestCoreHeadlineNamesTheAction(t *testing.T) {
	t.Setenv("COLUMNS", "")
	for _, tc := range []struct {
		kind string
		want string
	}{
		{core.ActionBuy, "Core  WOULD BUY 1,200 SYN"},
		{core.ActionSell, "Core  WOULD SELL 1,200 SYN"},
		{core.ActionSellAll, "Core  WOULD SELL ALL 1,200 SYN"},
		{core.ActionWait, "Core  WAITS"},
		{core.ActionHold, "Core  NO TRADE"},
	} {
		var out bytes.Buffer
		res := rpc.CoreTargetResult{Active: true, Status: rpc.CoreStatusReady, Instrument: &rpc.CoreInstrument{Symbol: "SYN", Currency: "EUR"}, Action: &core.Decision{Kind: tc.kind, Quantity: 1200, Why: "the reason"},
			Stage: &rpc.CoreStageView{State: "live"}, Evidence: &rpc.CoreEvidence{SeriesKey: "SYN", Missing: true}}
		renderCore(&Env{Stdout: &out}, res)
		first, rest, _ := strings.Cut(out.String(), "\n")
		if first != tc.want || !strings.Contains(rest, "spec compiled, not cited") || !strings.Contains(rest, "no history yet") {
			t.Errorf("%s:\n%s", tc.kind, out.String())
		}
	}
}
