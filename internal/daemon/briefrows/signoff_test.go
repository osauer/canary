// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/rpc"
)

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
