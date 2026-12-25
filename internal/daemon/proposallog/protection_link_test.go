// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestEdgeProtectionRequiresUniquePriorSubmittedEvidence(t *testing.T) {
	at := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "U", Mode: "paper"}
	statements := []flexstmt.Statement{{AccountID: "U", Trades: []*flexstmt.Trade{{RecordID: "trade", AccountID: "U", ConID: 123, ExecutionID: "exec", ExecutedAt: at}}}}
	event := orderbook.OrderJournalEvent{Account: "U", Mode: "paper", ConID: 123, ExecID: "exec", OrderRef: "order", PreviewTokenID: "token", At: at}
	proposal := Event{Type: "submitted", AccountID: "U", AccountMode: "paper", OrderRef: "order", PreviewTokenID: "token", Bucket: "risk_reduction", Key: "proposal", Revision: "revision", PolicyID: "policy", PolicyVersion: 1, PolicyFingerprint: rpc.Fingerprint{Version: "1", Key: "fingerprint"}, At: at.Add(-time.Second)}
	for _, kind := range []string{"exact", "future", "conflicting_policy", "conflicting_token", "wrong_account", "wrong_contract", "source_only", "missing_fingerprint"} {
		t.Run(kind, func(t *testing.T) {
			events := []orderbook.OrderJournalEvent{event}
			proposals := []Event{proposal}
			switch kind {
			case "future":
				proposals[0].At = at.Add(time.Second)
			case "conflicting_policy":
				p := proposal
				p.PolicyID = "other"
				proposals = append(proposals, p)
			case "conflicting_token":
				p := proposal
				p.PreviewTokenID = "other"
				proposals = append(proposals, p)
			case "wrong_account":
				events[0].Account = "OTHER"
			case "wrong_contract":
				events[0].ConID = 999
			case "source_only":
				proposals = nil
				events[0].Source = "risk_reduction"
			case "missing_fingerprint":
				proposals[0].PolicyFingerprint = rpc.Fingerprint{}
			}
			got := LinkProtection(scope, statements, events, proposals)
			if (len(got) == 1) != (kind == "exact") {
				t.Fatalf("%s linked=%d", kind, len(got))
			}
		})
	}
}
