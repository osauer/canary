// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// TestRegressionSpineSeparatesPositionIdentity preserves the identity boundary
// fixed by 205318b5. IBKR reuses symbols across bond issues and futures
// expiries; ConID and contract fields must therefore participate in the key.
func TestRegressionSpineSeparatesPositionIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		left  rpc.PositionView
		right rpc.PositionView
	}{
		{
			name:  "bond_contracts",
			left:  rpc.PositionView{Symbol: "T", SecType: "BOND", ConID: 500001},
			right: rpc.PositionView{Symbol: "T", SecType: "BOND", ConID: 500002},
		},
		{
			name:  "future_expiries",
			left:  rpc.PositionView{Symbol: "ES", SecType: rpc.SecTypeFuture, ConID: 600001, Expiry: "20260320"},
			right: rpc.PositionView{Symbol: "ES", SecType: rpc.SecTypeFuture, ConID: 600002, Expiry: "20260619"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if RowKey(test.left) == RowKey(test.right) {
				t.Fatalf("distinct %s share position key %q", test.name, RowKey(test.left))
			}
		})
	}
}
