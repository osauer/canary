// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// TestRegressionSpineRejectsUnsupportedReduction preserves the fail-closed
// boundary fixed by 37a5b805. A broad smoke cannot safely ask the broker to
// preview deliberately misclassified holdings, so this negative contract stays
// local and deterministic.
func TestRegressionSpineRejectsUnsupportedReduction(t *testing.T) {
	t.Parallel()
	for _, secType := range []string{"BOND", rpc.SecTypeFuture, rpc.SecTypeIndex, ""} {
		name := secType
		if name == "" {
			name = "unknown"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if reduceEligible(rpc.PositionView{SecType: secType, Quantity: 1}) {
				t.Fatalf("%q holding admitted to the stock/option reduction path", secType)
			}
		})
	}
}
