// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"strings"
	"testing"
	"time"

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
	health, degraded := BookHealth(infos, now)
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
