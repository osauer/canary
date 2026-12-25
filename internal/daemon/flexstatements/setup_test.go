// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReportingRetryDoesNotPromiseUnprovedSectionsWillArrive(t *testing.T) {
	result := &rpc.ReportingStatusResult{
		Local:            rpc.ReportingLocalStatus{Enabled: true, QueryConfigured: true, TokenFilePresent: true, TokenFilePrivate: true},
		Broker:           rpc.ReportingBrokerStatus{State: rpc.ReconReportStateRetryScheduled, Reason: rpc.ReconReportReasonReportNotReady},
		Evidence:         rpc.ReportingEvidenceStatus{State: rpc.ReportingEvidenceObserved},
		Requirements:     []rpc.ReportingSectionRequirement{{Key: "trades", Status: flexstmt.QueryRequirementEmpty}},
		UnprovedSections: []string{"trades"},
	}
	JudgeSetup(result, false)
	if result.State != rpc.ReportingStateBackfilling || strings.Contains(result.Action, "Empty sections remain unproved") {
		t.Fatalf("reporting retry contract=%+v", result)
	}
}

func TestReportingEmptySectionDoesNotBypassLaterFieldValidation(t *testing.T) {
	var coverage []flexstmt.SectionCoverage
	for _, section := range flexstmt.CanonicalQueryManifest() {
		coverage = append(coverage, flexstmt.SectionCoverage{Key: section.Key, Present: true})
	}
	check := func() *rpc.ReportingValidationResult {
		result := NewCandidate()
		JudgeCandidate(result, []flexstmt.Statement{{Coverage: coverage}})
		return result
	}
	if result := check(); result.Outcome != rpc.ReportingValidationReady || len(result.UnprovedSections) != 0 {
		t.Fatalf("empty activity requires intervention: %+v", result)
	}
	for i := range coverage {
		if coverage[i].Key == "transfers" {
			coverage[i].RowCount = 1
			coverage[i].ObservedFields = []string{"date"}
		}
	}
	if result := check(); result.Outcome != rpc.ReportingValidationActionRequired || result.ReadyForRotation || len(result.MissingRequirements) == 0 {
		t.Fatalf("populated transfer escaped field validation: %+v", result)
	}
}
