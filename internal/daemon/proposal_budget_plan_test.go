// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/premiumbudget"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The budget governor amendment: the advisory Rulebook review state (no
// review gate), the ranking by what a sale fixes, and the whole plan on the
// status and every row.

// budgetPlanLeg is a discretionary call (strike 100, 20 a share, 2,000 a
// contract) whose underlying price sets its time value: at 90 the premium is
// all time value, at 110 half, at 116 a fifth; nil leaves it unknown.
func budgetPlanLeg(symbol string, conID int, unrealized float64, underlying *float64) rpc.PositionView {
	row := budgetOptionLeg(symbol, conID, "C", 4, 2000, unrealized)
	row.Underlying = underlying
	return row
}

// budgetPlanBook holds four lines of 8,000 each, 32,000 at risk:
//
//	AAA  loss   500  50% time value  offends rules 2 and 13
//	BBB  loss   100 100% time value  offends rule 4
//	CCC  loss 3,000  20% time value  its issuer (GroupC) offends rule 1
//	DDD  loss 6,000  time value unknown, offends nothing open
//
// Largest loss first would sell DDD, then CCC; the amendment sells AAA
// (two open rules), then BBB (one rule, more time value than CCC).
func budgetPlanBook() *rpc.PositionsResult {
	return &rpc.PositionsResult{
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Options: []rpc.PositionView{
			budgetPlanLeg("DDD", 704, -6000, nil),
			budgetPlanLeg("CCC", 703, -3000, new(116.0)),
			budgetPlanLeg("BBB", 702, -100, new(90.0)),
			budgetPlanLeg("AAA", 701, -500, new(110.0)),
		},
	}
}

// budgetPlanRules is a synthetic Rulebook result. Only rows at watch or act
// among rules 1, 2, 4, 5, 13, 16 and 18 count, and only measured offenders:
// DDD appears on a passing row, an unknown row, rule 3, rule 17, and as an
// unmeasured offender of rule 13, none of which is relief.
func budgetPlanRules() *rpc.RulesResult {
	return &rpc.RulesResult{Rules: []risk.RuleRow{
		{ID: risk.RuleOptionLinePremium, Number: 2, Status: risk.RuleStatusWatch, Offenders: []risk.RuleOffender{
			{Symbol: "AAA", Leg: "AAA 20261218 C 100", Observed: 10, Status: risk.RuleStatusWatch}}},
		{ID: risk.RuleExitDiscipline, Number: 13, Status: risk.RuleStatusAct, Offenders: []risk.RuleOffender{
			{Symbol: "AAA", Leg: "AAA 20261218 C 100", Observed: 70, Status: risk.RuleStatusAct},
			{Symbol: "DDD", Leg: "DDD 20261218 C 100", Status: risk.RuleStatusUnknown}}},
		{ID: risk.RuleExtrinsicBudget, Number: 4, Status: risk.RuleStatusWatch, Offenders: []risk.RuleOffender{
			{Symbol: "BBB", Leg: "BBB 20261218 C 100", Observed: 10}}},
		{ID: risk.RuleSingleNameExposure, Number: 1, Status: risk.RuleStatusWatch, Offenders: []risk.RuleOffender{
			{Symbol: "GroupC", Observed: 12, Status: risk.RuleStatusWatch}}},
		{ID: risk.RuleExpiryRunway, Number: 5, Status: risk.RuleStatusPass, Offenders: []risk.RuleOffender{{Symbol: "DDD", Leg: "DDD 20261218 C 100"}}},
		{ID: risk.RuleDeltaSwing, Number: 16, Status: risk.RuleStatusUnknown, Offenders: []risk.RuleOffender{{Symbol: "DDD"}}},
		{ID: risk.RuleCashSellOnly, Number: 3, Status: risk.RuleStatusAct, Offenders: []risk.RuleOffender{{Symbol: "DDD", Leg: "DDD 20261218 C 100"}}},
		{ID: risk.RuleClusterStress, Number: 17, Status: risk.RuleStatusWatch, Offenders: []risk.RuleOffender{{Symbol: "DDD"}}},
	}}
}

// budgetPlanInput measures the book on the Rulebook basis: 32,000 at risk
// is 40% of an 80,000 NLV, over the calm set's 35% act level, so the total
// is cut back to 25% (20,000): 12,000, six contracts. No line is above the
// 10% line limit (8,000), so only the total pass sells.
func budgetPlanInput() premiumbudget.Input {
	rb := risk.DefaultRulebookPolicy()
	rb.IssuerGroups = map[string][]string{"GroupC": {"CCC", "CCD"}}
	return premiumbudget.Input{Rulebook: rb, RulebookStatus: reviewedRulebookStatus(), NLVBase: new(80000.0), AccountBaseCurrency: "EUR", Rules: budgetPlanRules()}
}

// reviewedRulebookStatus is an owner file in force, read cleanly, without
// Canary's review marker: the one review state that adds no advisory line.
func reviewedRulebookStatus() rpc.RulebookPolicyStatus {
	return rpc.RulebookPolicyStatus{Status: rpc.RulebookPolicyStatusActive, Source: policyfiles.RulebookSourceFile}
}

func budgetPlanPolicy(mode string, maxOrderNotional float64) policyfiles.Protection {
	p := budgetTestPolicy(mode, 0, 0)
	p.Buckets.BudgetReduction.Basis = rpc.BudgetBasisRulebook
	p.Buckets.BudgetReduction.MaxOrderNotional = maxOrderNotional
	return p
}

// budgetVetoSentence is the last detail line of every governor row.
const budgetVetoSentence = "waits the full veto window even under a latched brake: a reduction to budget is a discretionary-scale action, not a stop"

// budgetRowsFollowTheMode checks that the configured mode alone decided the
// rows and that each carries the review state's advisory line (none when
// note is empty) just before the veto sentence.
func budgetRowsFollowTheMode(t *testing.T, st *rpc.TradeProposalBudgetStatus, rows []rpc.TradeProposal, mode, review, note string) {
	t.Helper()
	shadow := mode == rpc.BudgetReductionModeShadow
	if st == nil || st.Mode != mode || st.Shadow != shadow || st.ShadowReason != "" || st.RulebookReview != review || st.Rows != 2 || len(rows) != 2 {
		t.Fatalf("status = %+v rows %d; want mode %s shadow %v review %s", st, len(rows), mode, shadow, review)
	}
	for _, row := range rows {
		if slices.ContainsFunc(row.Blockers, func(b rpc.TradingBlocker) bool { return strings.HasPrefix(b.Code, "rulebook_") }) {
			t.Fatalf("a review state blocks the row: %+v", row.Blockers)
		}
		if row.Shadow != shadow || row.AutomaticEligible() == shadow {
			t.Fatalf("row shadow %v automatic %v, want the mode's %s: %+v", row.Shadow, row.AutomaticEligible(), mode, row)
		}
		if shadow {
			if len(row.Blockers) == 0 || row.Blockers[0].Code != "shadow_mode" || row.State != rpc.TradeProposalStateBlocked {
				t.Fatalf("shadow row blockers = %+v", row.Blockers)
			}
			if got := shadowProposalBlockers(row); len(got) != 1 || got[0].Code != "shadow_mode" {
				t.Fatalf("shadow refusal = %+v", got)
			}
		} else if len(row.Blockers) != 0 || shadowProposalBlockers(row) != nil || queuedQueueableBlockers(row) != nil {
			t.Fatalf("active row refused: blockers %+v, preview %+v, queue %+v", row.Blockers, shadowProposalBlockers(row), queuedQueueableBlockers(row))
		}
		n := len(row.Details)
		if n < 2 || row.Details[n-1] != budgetVetoSentence {
			t.Fatalf("details = %q", row.Details)
		}
		advisory := slices.IndexFunc(row.Details, func(d string) bool { return strings.HasPrefix(d, "Rulebook limits: ") })
		switch {
		case note == "" && advisory >= 0:
			t.Fatalf("a reviewed file still carries an advisory line: %q", row.Details)
		case note != "" && (advisory != n-2 || row.Details[advisory] != note):
			t.Fatalf("advisory line = %d in %q, want %q before the veto sentence", advisory, row.Details, note)
		}
	}
}

// Armed, not shadow, since a person approves anyway: there is no review
// gate. An unreviewed Rulebook policy file no longer holds an active
// rulebook basis in shadow: the rows are ordinary proposals that preview,
// the queue and the pre-authorisation scheduler accept, and each names the
// review state in one advisory line.
func TestBudgetRulebookReviewIsAdvisory(t *testing.T) {
	now := optionExitTestTime()
	input := budgetPlanInput()
	input.RulebookStatus.Review = rpc.PolicyReviewUnreviewed
	const unreviewed = "Rulebook limits: Canary's defaults, not yet reviewed"
	rows, st := (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	budgetRowsFollowTheMode(t, st, rows, rpc.BudgetReductionModeActive, rpc.BudgetRulebookUnreviewed, unreviewed)
	if counts := proposalCounts(rows, "EUR"); counts.Actionable != 2 || counts.BudgetReductionShadow != 0 {
		t.Fatalf("counts = %+v", counts)
	}
	raw, err := json.Marshal(st)
	if err != nil || !strings.Contains(string(raw), `"rulebook_review":"unreviewed"`) || strings.Contains(string(raw), "shadow_reason") {
		t.Fatalf("status JSON = %s (err %v)", raw, err)
	}

	// A configured shadow mode is the only way the rows go to shadow, and
	// shadow_mode is then their only refusal.
	rows, st = (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeShadow, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	budgetRowsFollowTheMode(t, st, rows, rpc.BudgetReductionModeShadow, rpc.BudgetRulebookUnreviewed, unreviewed)

	// Reviewed: the same rows without the advisory line.
	input.RulebookStatus = reviewedRulebookStatus()
	rows, st = (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	budgetRowsFollowTheMode(t, st, rows, rpc.BudgetReductionModeActive, rpc.BudgetRulebookReviewed, "")

	// The declared-risk-capital basis sells against the owner's own caps:
	// it reads no Rulebook limits, so it names no review state.
	declared := budgetLatchedInput()
	declaredRows, st := (&proposalEngine{}).budgetReductionProposals(budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15), rpc.ProtectionPolicyStatus{}, declared, nil, budgetTestBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if st.Shadow || st.ShadowReason != "" || st.RulebookReview != "" || len(declaredRows) == 0 {
		t.Fatalf("declared basis status = %+v", st)
	}
	for _, row := range declaredRows {
		if slices.ContainsFunc(row.Details, func(d string) bool { return strings.HasPrefix(d, "Rulebook limits: ") }) {
			t.Fatalf("declared basis row names the Rulebook review: %q", row.Details)
		}
	}
}

// The mode is followed in every review state, read through the engine from a
// real policy manager: no file (the compiled baseline), Canary's template
// still marked unreviewed, a reviewed file, a file in drift, and a file in
// error after a good load and before any. Each state is named on the status
// and, unless reviewed, in one advisory line on every row.
func TestBudgetFollowsTheModeInEveryRulebookReviewState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := optionExitTestTime()
	check := func(t *testing.T, m *rulebookPolicyManager, review, note string) {
		t.Helper()
		gathered := (&proposalEngine{server: &Server{
			policies: policyRuntime{
				rulebookPolicies: m,
			},
		}}).budgetGovernorInput(nil, now)
		input := budgetPlanInput()
		input.RulebookStatus = gathered.RulebookStatus
		for _, mode := range []string{rpc.BudgetReductionModeActive, rpc.BudgetReductionModeShadow} {
			rows, st := (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(mode, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
			budgetRowsFollowTheMode(t, st, rows, mode, review, note)
		}
	}

	// No file: Canary's compiled baseline is in force.
	m, path, _ := rulebookTestManager(t)
	m.reload()
	check(t, m, rpc.BudgetRulebookNoFile, "Rulebook limits: no Rulebook policy file; compiled defaults")
	// An engine without a policy manager reads the same way.
	if review, _ := premiumbudget.RulebookReview((&proposalEngine{}).budgetGovernorInput(nil, now).RulebookStatus); review != rpc.BudgetRulebookNoFile {
		t.Fatalf("bare engine review = %q", review)
	}
	// Canary's template, still marked unreviewed.
	writeRulebookTestFile(t, path, policyfiles.UnreviewedMarker+"\npolicy_id = \"synthetic\"\npolicy_version = 1\nfx_exposure_watch_pct = 70\n")
	m.reload()
	check(t, m, rpc.BudgetRulebookUnreviewed, "Rulebook limits: Canary's defaults, not yet reviewed")
	// Reviewed: the marker line deleted.
	writeRulebookTestFile(t, path, "policy_id = \"synthetic\"\npolicy_version = 1\nfx_exposure_watch_pct = 70\n")
	m.reload()
	check(t, m, rpc.BudgetRulebookReviewed, "")
	// Drift: an edit without a higher policy_version is not the file in force.
	writeRulebookTestFile(t, path, "policy_id = \"synthetic\"\npolicy_version = 1\nfx_exposure_watch_pct = 50\n")
	m.reload()
	check(t, m, rpc.BudgetRulebookDrift, "Rulebook limits: the file on disk is not the one in force")
	// Error: an unreadable file keeps the last good file in force.
	writeRulebookTestFile(t, path, "policy_id = \"synthetic\"\npolicy_version = 2\nnot_a_rulebook_key = 1\n")
	m.reload()
	check(t, m, rpc.BudgetRulebookError, "Rulebook limits: the file could not be read; the last good file applies")
	// Error before any good file: the compiled baseline applies.
	first, firstPath, _ := rulebookTestManager(t)
	writeRulebookTestFile(t, firstPath, "not_a_rulebook_key = 1\n")
	first.reload()
	check(t, first, rpc.BudgetRulebookError, "Rulebook limits: the file could not be read; Canary's compiled defaults apply")
}

// The engine reads the status of the file in force and the Rulebook result
// the daemon holds; deleting the marker line reads reviewed at the next
// reload.
func TestBudgetGovernorInputReadsTheReviewAndTheHeldRulebookResult(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m, path, _ := rulebookTestManager(t)
	writeRulebookTestFile(t, path, policyfiles.UnreviewedMarker+"\npolicy_id = \"synthetic\"\npolicy_version = 1\n")
	m.reload()
	now := time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC)
	port := 7497
	srv := &Server{
		cfg: &config.Resolved{Gateway: config.Gateway{Account: "DU1234567", Port: &port}},
		now: func() time.Time { return now },
		policies: policyRuntime{
			rulebookPolicies: m,
		},
	}
	policy, _ := m.Active()
	fp := rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: policy.FingerprintKey()}
	srv.rules.lastRules, srv.rules.lastRulesAt = &rpc.RulesResult{AsOf: now, PolicyFingerprint: &fp, Rules: budgetPlanRules().Rules}, now
	srv.rules.lastRulesScope = stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}

	in := (&proposalEngine{server: srv}).budgetGovernorInput(nil, now)
	if in.RulebookStatus.Review != rpc.PolicyReviewUnreviewed || in.RulebookStatus.Path != path || in.Rules == nil || len(in.Rules.Rules) != len(budgetPlanRules().Rules) {
		t.Fatalf("input = status %+v rules %v", in.RulebookStatus, in.Rules)
	}
	writeRulebookTestFile(t, path, "policy_id = \"synthetic\"\npolicy_version = 1\n")
	m.reload()
	if in := (&proposalEngine{server: srv}).budgetGovernorInput(nil, now); in.RulebookStatus.Review != "" {
		t.Fatalf("reviewed file still reads unreviewed: %+v", in.RulebookStatus)
	} else if review, note := premiumbudget.RulebookReview(in.RulebookStatus); review != rpc.BudgetRulebookReviewed || note != "" {
		t.Fatalf("reviewed file review = %q %q", review, note)
	}
	// A result older than the preview window is not current: no relief.
	srv.rules.lastRulesAt = now.Add(-rulesPreviewTTL - time.Second)
	if in := (&proposalEngine{server: srv}).budgetGovernorInput(nil, now); in.Rules != nil {
		t.Fatal("a stale Rulebook result was read")
	}
}

// G2: relief beats time value, time value beats loss, on both bases; a
// ranking without a Rulebook result falls back to time value, then loss, and
// says so.
func TestBudgetRankingReliefThenTimeValueThenLoss(t *testing.T) {
	now := optionExitTestTime()
	rows, st := (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, budgetPlanInput(), nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	assertBudgetRowsReduceOnly(t, rows, budgetPlanBook())
	byID := budgetRowsByConID(rows)
	if len(rows) != 2 || byID[701].Quantity != 4 || byID[701].Budget.Order != 1 || byID[702].Quantity != 2 || byID[702].Budget.Order != 2 || st.RankingWithoutRulebook {
		t.Fatalf("rows %+v status %+v", byID, st)
	}
	if !strings.Contains(byID[702].Reason, "2nd in the reduction order (most open Rulebook rules relieved first, then most time value, then largest loss)") {
		t.Fatalf("reason does not name the order: %q", byID[702].Reason)
	}
	var ranked []int
	for _, c := range st.Candidates {
		ranked = append(ranked, c.Contract.ConID)
	}
	if !slices.Equal(ranked, []int{701, 702, 703}) {
		t.Fatalf("candidates = %v", ranked)
	}
	if c := st.Candidates[2]; !slices.Equal(c.Relief, []string{risk.RuleSingleNameExposure}) {
		t.Fatalf("issuer-group relief = %+v", c)
	}

	// The declared-risk-capital basis runs the same algorithm: 32,000 against
	// a 40% cap of 50,000 is 12,000 over, and no line exceeds 20%.
	declared := budgetLatchedInput()
	declared.Rulebook, declared.Rules = budgetPlanInput().Rulebook, budgetPlanRules()
	rows, _ = (&proposalEngine{}).budgetReductionProposals(budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 20), rpc.ProtectionPolicyStatus{}, declared, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if byID := budgetRowsByConID(rows); len(rows) != 2 || byID[701].Quantity != 4 || byID[702].Quantity != 2 {
		t.Fatalf("declared basis rows = %+v", byID)
	}

	// No Rulebook result: nobody relieves anything, time value leads (BBB
	// 100%, AAA 50%), and the status and reason say so.
	input := budgetPlanInput()
	input.Rules = nil
	rows, st = (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	byID = budgetRowsByConID(rows)
	if !st.RankingWithoutRulebook || byID[702].Quantity != 4 || byID[701].Quantity != 2 || len(rows) != 2 ||
		!strings.Contains(byID[701].Reason, "no current Rulebook result, so most time value first, then largest loss") ||
		st.Candidates[0].Why != "no Rulebook result; 100% time value; unrealised −100" {
		t.Fatalf("without rulebook: rows %+v status %+v", byID, st)
	}
}

// G3: the status carries at most three candidates and the whole plan; a plan
// that max_order_notional holds back runs into cycle 2, and every row names
// its place in the plan, what else it relieves and the next two candidates.
func TestBudgetPlanCandidatesCyclesAndDetails(t *testing.T) {
	now := optionExitTestTime()
	// 4,000 per order at 2,000 a contract: AAA's 4 go in two cycles.
	rows, st := (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 4000), rpc.ProtectionPolicyStatus{}, budgetPlanInput(), nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Candidates []map[string]any `json:"candidates"`
		Plan       []map[string]any `json:"plan"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Candidates) != 3 || len(wire.Plan) != 3 {
		t.Fatalf("status JSON = %s", raw)
	}
	first := wire.Candidates[0]
	if first["rank"] != 1.0 || first["contracts"] != 4.0 || first["unit_value_base"] != 2000.0 || first["time_value_pct"] != 50.0 ||
		first["unrealized_pnl_base"] != -500.0 || first["why"] != "offends 2 open rules; 50% time value; unrealised −500" ||
		!slices.Equal(anyStrings(first["relief"]), []string{risk.RuleOptionLinePremium, risk.RuleExitDiscipline}) ||
		first["contract"].(map[string]any)["con_id"] != 701.0 || first["contract"].(map[string]any)["right"] != "C" ||
		first["contract"].(map[string]any)["strike"] != 100.0 || first["contract"].(map[string]any)["expiry"] != "20261218" {
		t.Fatalf("first candidate = %v", first)
	}
	type order struct {
		conID, contracts, cycle, rank int
		raises                        float64
	}
	var plan []order
	for _, o := range st.Plan {
		plan = append(plan, order{o.Contract.ConID, o.Contracts, o.Cycle, o.Rank, o.RaisesBase})
	}
	if !slices.Equal(plan, []order{{701, 2, 1, 1, 4000}, {701, 2, 2, 1, 4000}, {702, 2, 1, 2, 4000}}) {
		t.Fatalf("plan = %+v", plan)
	}
	byID := budgetRowsByConID(rows)
	aaa, bbb := byID[701], byID[702]
	if aaa.Quantity != 2 || bbb.Quantity != 2 {
		t.Fatalf("rows AAA %d BBB %d", aaa.Quantity, bbb.Quantity)
	}
	for _, want := range []string{
		"order 1 of 3 in the plan; order 2 of 3 (2 contracts of the same line) follows after this fill",
		"also relieves rule 2 (line 10.0% of NLV), rule 13 (70% of premium lost)",
		"alternatives: 2nd BBB 20261218 C 100 (offends 1 open rule; 100% time value; unrealised −100); 3rd CCC 20261218 C 100 (offends 1 open rule; 20% time value; unrealised −3.0k)",
	} {
		if !slices.Contains(aaa.Details, want) {
			t.Fatalf("AAA details miss %q:\n%s", want, strings.Join(aaa.Details, "\n"))
		}
	}
	for _, want := range []string{
		"order 3 of 3 in the plan, the last",
		"also relieves rule 4",
		"alternatives: 3rd CCC 20261218 C 100 (offends 1 open rule; 20% time value; unrealised −3.0k); 4th DDD 20261218 C 100 (offends no open rule; time value unknown; unrealised −6.0k)",
	} {
		if !slices.Contains(bbb.Details, want) {
			t.Fatalf("BBB details miss %q:\n%s", want, strings.Join(bbb.Details, "\n"))
		}
	}
	// The veto sentence stays last.
	if last := aaa.Details[len(aaa.Details)-1]; !strings.HasPrefix(last, "waits the full veto window") {
		t.Fatalf("last detail = %q", last)
	}

	// Unheld, the next order is the next line.
	rows, st = (&proposalEngine{}).budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, budgetPlanInput(), nil, budgetPlanBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if aaa := budgetRowsByConID(rows)[701]; len(st.Plan) != 2 || st.Plan[1].Cycle != 1 ||
		!slices.Contains(aaa.Details, "order 1 of 2 in the plan; order 2 of 2 (2 contracts of BBB 20261218 C 100) is the next line") {
		t.Fatalf("unheld plan %+v details %q", st.Plan, aaa.Details)
	}
	// A snapshot copy owns the new lists.
	copied := proposalrow.CloneBudgetStatus(st)
	copied.Candidates[0].Relief[0], *copied.Candidates[0].TimeValuePct, copied.Plan[0].Contracts = "x", 0, 99
	if st.Candidates[0].Relief[0] != risk.RuleOptionLinePremium || *st.Candidates[0].TimeValuePct != 50 || st.Plan[0].Contracts != 4 {
		t.Fatal("the snapshot copy shares the candidates or the plan")
	}
}

// Ignoring a row takes its line out of the plan: the next refresh sells the
// next candidates instead, and the ignored line is no longer a candidate.
func TestBudgetIgnoredLineMovesThePlanToTheNextCandidate(t *testing.T) {
	book := budgetPlanBook()
	engine := &proposalEngine{ignored: map[string]struct{}{}}
	for _, row := range book.Options {
		if row.ConID == 701 {
			engine.ignored[proposallog.IgnoreKey(stateio.BrokerScope{}, premiumbudget.RowKey(row))] = struct{}{}
		}
	}
	rows, st := engine.budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, budgetPlanInput(), nil, book, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
	byID := budgetRowsByConID(rows)
	if _, ok := byID[701]; ok || len(rows) != 2 || byID[702].Quantity != 4 || byID[703].Quantity != 2 || st.Rows != 2 {
		t.Fatalf("rows %+v", byID)
	}
	if st.Candidates[0].Contract.ConID != 702 || st.Candidates[0].Rank != 1 || slices.ContainsFunc(st.Candidates, func(c rpc.TradeProposalBudgetCandidate) bool { return c.Contract.ConID == 701 }) {
		t.Fatalf("candidates = %+v", st.Candidates)
	}
}

func anyStrings(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}

// budgetHoldRows is one generation of the governor on the plan book.
func budgetHoldRows(e *proposalEngine, input premiumbudget.Input, pos *rpc.PositionsResult) ([]rpc.TradeProposal, *rpc.TradeProposalBudgetStatus) {
	return e.budgetReductionProposals(budgetPlanPolicy(rpc.BudgetReductionModeActive, 1e9), rpc.ProtectionPolicyStatus{}, input, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
}

// Without a result to rank by, no line is chosen: the standing sales stay as
// they were, refused, and only while their position stands. The next result
// frees them.
func TestBudgetSalesWaitForTheRulebookRanking(t *testing.T) {
	e := &proposalEngine{}
	ranked, _ := budgetHoldRows(e, budgetPlanInput(), budgetPlanBook())
	ranked[1].Blockers = []rpc.TradingBlocker{{Code: "covered_by_proposal"}}
	e.snapshot = rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, Proposals: ranked}

	pending := budgetPlanInput()
	pending.Rules, pending.RulesPending = nil, true
	held, st := budgetHoldRows(e, pending, budgetPlanBook())
	if !st.Held || st.Rows != 2 || len(st.Candidates) != 0 || len(st.Plan) != 0 || !strings.Contains(st.Reason, "held: waiting for the Rulebook") {
		t.Fatalf("status = %+v", st)
	}
	for i, row := range held {
		if row.Key != ranked[i].Key || row.Quantity != ranked[i].Quantity || row.Reason != ranked[i].Reason {
			t.Fatalf("held row %d is not the standing one: %+v", i, row)
		}
		if b := sizingHeldBlockers(row); len(b) != 1 || b[0].Code != budgetSizingHeldCode {
			t.Fatalf("a held sale is not refused: %+v", b)
		}
	}
	// The free row keeps its automatic record; the covered one starts none.
	if len(held[0].Blockers) != 0 || len(held[1].Blockers) == 0 {
		t.Fatalf("blockers = %+v, %+v", held[0].Blockers, held[1].Blockers)
	}
	if ranked[0].Budget.Held {
		t.Fatal("holding a row changed the served snapshot")
	}

	moved := budgetPlanBook()
	moved.Options[slices.IndexFunc(moved.Options, func(r rpc.PositionView) bool { return r.ConID == 701 })].Quantity--
	if rows, _ := budgetHoldRows(e, pending, moved); len(rows) != 1 || rows[0].Contract.ConID != 702 {
		t.Fatalf("a sale of a changed position stood: %+v", rows)
	}
	if rows, st := budgetHoldRows(&proposalEngine{}, pending, budgetPlanBook()); len(rows) != 0 || !st.Held {
		t.Fatalf("a sale was chosen without a ranking: %+v", rows)
	}

	e.snapshot.Proposals = held
	freed, st := budgetHoldRows(e, budgetPlanInput(), budgetPlanBook())
	if st.Held || len(freed) != 2 || len(sizingHeldBlockers(freed[0])) != 0 || freed[0].Quantity != ranked[0].Quantity {
		t.Fatalf("the result did not free the sales: %+v %+v", st, freed)
	}
}

// A line over its own limit is sold whatever the ranking says, so it does not
// wait; neither does any sale while the Rulebook is switched off.
func TestBudgetSalesThatNeedNoRankingDoNotWait(t *testing.T) {
	perLine := budgetPlanInput()
	perLine.NLVBase = new(100000.0) // 32% at risk, under the 35% act level
	perLine.Rulebook.OptionLineActPct = 6
	perLine.Rules, perLine.RulesPending = nil, true
	rows, st := budgetHoldRows(&proposalEngine{}, perLine, budgetPlanBook())
	if st.Held || len(rows) != 4 || len(sizingHeldBlockers(rows[0])) != 0 {
		t.Fatalf("per-line sales: held %v rows %+v", st.Held, rows)
	}
	off := budgetPlanInput()
	off.Rules = nil
	if rows, st := budgetHoldRows(&proposalEngine{}, off, budgetPlanBook()); st.Held || !st.RankingWithoutRulebook || len(rows) != 2 {
		t.Fatalf("Rulebook off: %+v", st)
	}
}

// A result judged before the account or the positions arrived knows none of
// the ranking's rules and ranks nothing.
func TestBudgetRankingNeedsAMeasuredRule(t *testing.T) {
	result := func(statuses ...string) *rpc.RulesResult {
		ids := []string{risk.RuleOptionLinePremium, risk.RuleExitDiscipline}
		r := &rpc.RulesResult{Rules: []risk.RuleRow{{ID: risk.RuleCashSellOnly, Status: risk.RuleStatusPass}}}
		for i, s := range statuses {
			r.Rules = append(r.Rules, risk.RuleRow{ID: ids[i], Status: s})
		}
		return r
	}
	for name, tc := range map[string]struct {
		rules *rpc.RulesResult
		want  bool
	}{
		"none":         {nil, false},
		"empty":        {&rpc.RulesResult{}, false},
		"all unknown":  {result(risk.RuleStatusUnknown, risk.RuleStatusUnknown), false},
		"one measured": {result(risk.RuleStatusUnknown, risk.RuleStatusPass), true},
		"none in use":  {result(risk.RuleStatusNotEvaluated, risk.RuleStatusNotEvaluated), true},
	} {
		if got := premiumbudget.RulesRank(tc.rules); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The smaller budget sale waits with the mandate's only while no verdict
// measures the book: a verdict that cannot judge it frees the budget sale.
func TestBudgetSaleWaitsBehindAnUnreadMandateOnly(t *testing.T) {
	rows := func(mandateQty, budgetQty int, held bool, why string) rpc.TradeProposal {
		contract := rpc.ContractParams{ConID: 701}
		out := []rpc.TradeProposal{
			{Bucket: rpc.TradeProposalBucketBudgetReduction, Action: rpc.OrderActionSell, Contract: contract, Quantity: budgetQty, Budget: &rpc.TradeProposalBudget{}},
			{Bucket: rpc.TradeProposalBucketMandateReduction, Action: rpc.OrderActionSell, Contract: contract, Quantity: mandateQty, Mandate: &rpc.TradeProposalMandate{Held: held, HoldReason: why}},
		}
		holdBudgetBehindMandate(out)
		return out[0]
	}
	for name, tc := range map[string]struct {
		row  rpc.TradeProposal
		want bool
	}{
		"smaller, no verdict":      {rows(16, 10, true, mandateNoVerdictWhy), true},
		"as large, no verdict":     {rows(16, 16, true, mandateNoVerdictWhy), false},
		"smaller, unknown verdict": {rows(16, 10, true, "daily history for SYN is stale"), false},
		"smaller, measured":        {rows(16, 10, false, ""), false},
	} {
		if got := len(sizingHeldBlockers(tc.row)) > 0; got != tc.want || got != (len(tc.row.Blockers) > 0) {
			t.Errorf("%s: held %v blockers %v, want %v", name, got, tc.row.Blockers, tc.want)
		}
	}
}

// A held budget sale keeps its automatic record and its window, is never
// attempted, and goes without a new window once it is confirmed.
func TestBudgetHeldSaleHoldsItsRecord(t *testing.T) {
	t.Parallel()
	rig := newAutomaticTestRig(t, strings.Replace(automaticMandateAuthority, rpc.PreAuthorisedBucketMandateReduction, rpc.PreAuthorisedBucketBudgetReduction, 1))
	prop := rig.mandateProposal(automaticTestStockRow(), 40, 1, 1)
	prop.Bucket, prop.Mandate, prop.Budget = rpc.TradeProposalBucketBudgetReduction, nil, &rpc.TradeProposalBudget{}
	held := prop
	held.Budget = &rpc.TradeProposalBudget{Held: true, HoldReason: budgetRankingWhy}
	revision := rig.install(prop)
	rig.cycle()
	rec := rig.record(prop.Key, revision)
	rig.notice(rec)
	due := rec.SubmitAt
	if again := rig.install(held); again != revision {
		t.Fatalf("holding the row changed its revision: %s → %s", revision, again)
	}
	rig.advance(31 * time.Minute)
	rig.cycle()
	rec = rig.record(prop.Key, revision)
	if rig.revalidations != 0 || !rec.waiting() || rec.HoldReason != automaticHoldBudgetRanking || !rec.SubmitAt.Equal(due) {
		t.Fatalf("held: attempts %d record %+v", rig.revalidations, rec)
	}
	rig.install(prop)
	rig.cycle()
	if rig.revalidations != 1 {
		t.Fatalf("attempts after the hold = %d, want 1", rig.revalidations)
	}
}
