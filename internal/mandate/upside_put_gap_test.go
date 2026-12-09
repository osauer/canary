package mandate

import "testing"

func TestUpsideLoserIncludesLongPut(t *testing.T) {
	longPut := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "P", Quantity: 5}}
	if !upsideLoser(longPut, "AAPL") {
		t.Fatal("upsideLoser(long put) = false, want true")
	}
	longCall := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "C", Quantity: 5}}
	if upsideLoser(longCall, "AAPL") {
		t.Fatal("upsideLoser(long call) = true, want false")
	}
	shortPut := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "P", Quantity: -5}}
	if upsideLoser(shortPut, "AAPL") {
		t.Fatal("upsideLoser(short put) = true, want false")
	}
}
