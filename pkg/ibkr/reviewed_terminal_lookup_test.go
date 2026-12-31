// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"errors"
	"testing"
	"time"
)

// A held stock with reviewed terminal evidence (an issuer that cancelled its
// shares) has no security definition at the broker. A contract lookup for it
// can only come back as the broker's code 200, so neither lookup may ask.
func TestReviewedTerminalStockLookupsDoNotAskTheBroker(t *testing.T) {
	t.Parallel()
	c, _, g := histTFixture(t)
	c.SetReviewedTerminal(map[string]ReviewedTerminalStock{"SYNTHQ": {ConID: 4242}})
	held := Contract{Symbol: "SYNTHQ", ConID: 4242, SecType: "STK", Exchange: "SMART", Currency: "USD"}

	if _, err := c.ContractDetailsFirst(t.Context(), held, 50*time.Millisecond); !errors.Is(err, ErrSymbolInactive) {
		t.Fatalf("first-listing lookup error = %v, want %v", err, ErrSymbolInactive)
	}
	binding, ok := c.CaptureSession()
	if !ok {
		t.Fatal("capture session")
	}
	if _, err := c.ResolveOrderContractForSession(t.Context(), binding, held, 50*time.Millisecond); !errors.Is(err, ErrSymbolInactive) {
		t.Fatalf("order contract resolution error = %v, want %v", err, ErrSymbolInactive)
	}
	if lookups := g.framesByID(reqContractData); len(lookups) != 0 {
		t.Fatalf("the broker was asked %d times for a reviewed terminal stock: %v", len(lookups), lookups)
	}

	// Another contract under the same ticker is not covered by the review.
	other := held
	other.ConID = 5151
	if _, err := c.ContractDetailsFirst(t.Context(), other, 50*time.Millisecond); errors.Is(err, ErrSymbolInactive) {
		t.Fatal("a different contract under the same ticker was refused without asking")
	}
	if lookups := g.framesByID(reqContractData); len(lookups) != 1 {
		t.Fatalf("lookups for the other contract = %d, want 1", len(lookups))
	}
}
