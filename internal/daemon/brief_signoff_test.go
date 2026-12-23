// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func signoffTestConstitution(require *bool) *risk.Constitution {
	c := &risk.Constitution{
		Kind:          risk.ConstitutionKind,
		SchemaVersion: 1,
		PolicyID:      "risk-constitution",
		PolicyVersion: 4,
	}
	c.Inventory.RequireSignoff = require
	return c
}

func driftInventory() []rpc.PolicyPinStatus {
	return []rpc.PolicyPinStatus{
		{Policy: "rulebook", PinnedID: "rulebook-v2", PinnedVersion: "2", LiveID: "rulebook-v2", LiveVersion: "2", Status: "match"},
		{Policy: "protection", PinnedID: "protection-mvp", PinnedVersion: "3", LiveID: "protection-mvp", LiveVersion: "5", Status: "drift"},
		{Policy: "stress", PinnedID: "active-v1", PinnedVersion: "risk-policy-v1", LiveID: "active-v1", LiveVersion: "risk-policy-v1", Status: "match"},
	}
}

func TestComposeBriefRiskPolicyDriftFollowsSignoffMode(t *testing.T) {
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)

	informational := composeBriefRisk(&rpc.RiskPolicyResult{Inventory: driftInventory()}, nil, now)
	if got := informational.PolicyDrift.Status; got != rpc.BriefStatusOK {
		t.Fatalf("drift without sign-off = %s, want ok (informational)", got)
	}
	if len(informational.PolicyDrift.Rows) != 1 || informational.PolicyDrift.Rows[0].Policy != "protection" {
		t.Fatalf("informational mode must still disclose the changed sibling: %+v", informational.PolicyDrift.Rows)
	}
	if !strings.Contains(informational.PolicyDrift.Detail, "sign-off is not required") {
		t.Fatalf("informational detail = %q", informational.PolicyDrift.Detail)
	}

	strict := composeBriefRisk(&rpc.RiskPolicyResult{Inventory: driftInventory(), SignoffRequired: true}, nil, now)
	if got := strict.PolicyDrift.Status; got != rpc.BriefStatusDegraded {
		t.Fatalf("drift with sign-off required = %s, want degraded", got)
	}

	unavailable := driftInventory()
	unavailable[1] = rpc.PolicyPinStatus{Policy: "protection", Status: "unavailable"}
	unreadable := composeBriefRisk(&rpc.RiskPolicyResult{Inventory: unavailable}, nil, now)
	if got := unreadable.PolicyDrift.Status; got != rpc.BriefStatusDegraded {
		t.Fatalf("an unreadable live identity is a data gap in any mode, got %s", got)
	}
}

func TestGovernanceMonthlyPulseIgnoresPinsWithoutSignoff(t *testing.T) {
	now := time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)
	var s Server

	run := func(c *risk.Constitution) risk.MonthlyPulseEvaluation {
		authority := nudgeAuthorityState{cadenceEligible: true, policyIdentity: nudgePolicyIdentity(c)}
		authority.report.Inventory = driftInventory()
		return s.governanceMonthlyPulseForAuthority(authority, c, nil, now)
	}

	if got := run(signoffTestConstitution(nil)); got.Status != risk.MonthlyPulseStatusCompleted {
		t.Fatalf("drift without sign-off must not hold the pulse open: %+v", got)
	}
	if got := run(signoffTestConstitution(new(true))); got.Status != risk.MonthlyPulseStatusBlocked {
		t.Fatalf("drift with require_signoff=true must block the pulse: %+v", got)
	}
}

func narrativeText(n *rpc.BriefNarrative) string {
	var b strings.Builder
	for _, run := range n.Lead {
		b.WriteString(run.Text)
	}
	for _, paragraph := range append(append([]rpc.BriefParagraph{}, n.Review...), n.Ready...) {
		for _, run := range paragraph.Runs {
			b.WriteString(run.Text)
		}
	}
	for _, run := range n.Coda {
		b.WriteString(run.Text)
	}
	return b.String()
}

func TestBriefNarrativeMentionsPinsOnlyWhenSignoffMatters(t *testing.T) {
	rows := []rpc.PolicyPinStatus{{Policy: "protection", PinnedID: "protection-mvp", PinnedVersion: "3", LiveID: "protection-mvp", LiveVersion: "5", Status: "drift"}}

	informational := &rpc.BriefResult{Ready: rpc.BriefReadySection{PolicyDrift: rpc.BriefPolicyDriftRow{
		BriefRowState: rpc.BriefRowState{Status: rpc.BriefStatusOK, Detail: "1 sibling-policy pin(s) differ from live; sign-off is not required"},
		Rows:          rows,
	}}}
	if got := narrativeText(briefview.ComposeNarrative(informational)); strings.Contains(got, "pin") {
		t.Fatalf("informational pins leaked into the narrative: %q", got)
	}

	strict := &rpc.BriefResult{Ready: rpc.BriefReadySection{PolicyDrift: rpc.BriefPolicyDriftRow{
		BriefRowState:   rpc.BriefRowState{Status: rpc.BriefStatusDegraded, Detail: "1 sibling-policy approval pin(s) do not match"},
		Rows:            rows,
		SignoffRequired: true,
	}}}
	if got := narrativeText(briefview.ComposeNarrative(strict)); !strings.Contains(got, "not match") {
		t.Fatalf("required sign-off drift lost its narrative sentence: %q", got)
	}
}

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
	health, degraded := rulesEarningsSourceHealth(infos, now)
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

// A trader never types an earnings date: the brief's earnings row names no
// settings key, for a name with no published date or one whose override has
// elapsed.
func TestBriefEarningsRowAsksForNoHandTypedDate(t *testing.T) {
	rules := &rpc.RulesResult{Enabled: true, Status: "ok", Earnings: []rpc.EarningsInfo{
		{Symbol: "SYNTH", Source: "fetched", Status: rpc.EarningsStatusNoDatePublished, Reason: rpc.EarningsStatusNoDatePublished},
		{Symbol: "SYNTHB", Source: "fetched", Status: rpc.EarningsStatusReported, Reason: "reported", ReportedOn: "2026-10-29", OverrideElapsed: "2026-10-29"},
		{Symbol: "SPY", Source: "security_type", Status: rpc.EarningsStatusNotApplicable},
	}}
	var detail string
	for _, row := range briefMarketEventRows(&rpc.MarketEventsResult{}, rules, nil, true) {
		if row.Kind == "earnings" {
			detail = row.Detail
		}
	}
	if !strings.Contains(detail, "SYNTH") {
		t.Fatalf("earnings row lost the unresolved name: %q", detail)
	}
	for _, reject := range []string{"earnings_overrides", "settings key", "override"} {
		if strings.Contains(detail, reject) {
			t.Fatalf("earnings row asks for a hand-typed date (%q): %q", reject, detail)
		}
	}
}

func TestFlagClosedOptionSessionUsesTheOfficialCalendar(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	options := []rpc.PositionView{{Symbol: "SYNTH", Expiry: "20261016", Right: "C", Strike: 100}}

	// Thanksgiving 2026: a weekday the holiday-blind clock helper calls open.
	flagClosedOptionSession(options, time.Date(2026, time.November, 26, 12, 0, 0, 0, newYork))
	if !positionWarningHasCode(options[0].WarningDetails, "options_closed") {
		t.Fatal("holiday session must carry the options_closed warning")
	}

	open := []rpc.PositionView{{Symbol: "SYNTH", Expiry: "20261016", Right: "C", Strike: 100}}
	flagClosedOptionSession(open, time.Date(2026, time.August, 13, 12, 0, 0, 0, newYork))
	if positionWarningHasCode(open[0].WarningDetails, "options_closed") {
		t.Fatal("regular open session must not flag options_closed")
	}
}
