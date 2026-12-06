//go:build trading

package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v3/internal/rpc"
)

// U1. A hand-placed sale of the bought put of the SYNB bear put spread,
// driven through the real preview path against the simulated broker: it is
// refused before any frame is sent, not even a WhatIf, and names the sold
// put it would leave uncovered. The spread is still held as it was.
func TestSimulatedTWSHandPlacedSaleNeverUncoversAShortOption(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	st := d.heldVertical()
	var long rpc.ContractParams
	for _, leg := range st.Legs {
		if leg.Ratio > 0 {
			long = leg.Contract
		}
	}
	if long.ConID <= 0 {
		t.Fatalf("no bought leg in %+v", st)
	}
	limit := 1.0
	_, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL",
		Contract: long, Quantity: 1, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr == nil || !strings.Contains(rerr.Message, "short put on SYNB uncovered") {
		t.Fatalf("hand-placed sale of the spread's bought put: %+v, want the uncovered-short refusal", rerr)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("the refused sale sent %d order frames", len(frames))
	}
	if units := d.strategyUnits(st.ID); units != st.Units {
		t.Fatalf("the spread holds %d units after the refusal, want %d", units, st.Units)
	}
}
