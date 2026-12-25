// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The account summary feeds rule 19 only the fields the broker reported:
// an unreported or non-finite field stays nil, never a zero. The look-ahead
// excess liquidity (amendment 19 R3) follows the same rule.
func TestRulebookMarginInputsReadOnlyReportedFields(t *testing.T) {
	acct := &rpc.AccountResult{ExcessLiquidity: 22000, LookAheadExcess: 18000, InitialMargin: 55000, MaintenanceMargin: 40000}
	all := accountSummaryAuthority{ExcessLiquidityAvailable: true, LookAheadExcessLiquidityAvailable: true, InitialMarginAvailable: true, MaintenanceMarginAvailable: true}
	excess, lookAhead, initial, maintenance := rulebookMarginInputs(acct, all)
	if excess == nil || *excess != 22000 || lookAhead == nil || *lookAhead != 18000 || initial == nil || *initial != 55000 || maintenance == nil || *maintenance != 40000 {
		t.Fatalf("reported fields: %v %v %v %v", excess, lookAhead, initial, maintenance)
	}
	if excess, lookAhead, initial, maintenance := rulebookMarginInputs(acct, accountSummaryAuthority{}); excess != nil || lookAhead != nil || initial != nil || maintenance != nil {
		t.Fatalf("unreported fields read as numbers: %v %v %v %v", excess, lookAhead, initial, maintenance)
	}
	current := all
	current.LookAheadExcessLiquidityAvailable = false
	if excess, lookAhead, _, _ := rulebookMarginInputs(acct, current); excess == nil || lookAhead != nil {
		t.Fatalf("current only: excess %v look-ahead %v", excess, lookAhead)
	}
	acct.ExcessLiquidity, acct.LookAheadExcess = math.Inf(1), math.NaN()
	if excess, lookAhead, _, _ := rulebookMarginInputs(acct, all); excess != nil || lookAhead != nil {
		t.Fatalf("a non-finite excess liquidity was read: %v %v", excess, lookAhead)
	}
	if excess, lookAhead, initial, maintenance := rulebookMarginInputs(nil, all); excess != nil || lookAhead != nil || initial != nil || maintenance != nil {
		t.Fatal("no account summary produced inputs")
	}
}
