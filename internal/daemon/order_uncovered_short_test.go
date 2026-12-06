package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v3/internal/rpc"
)

// Owner decision 2026-12-06 15:12 CET: a hand-placed order that would leave
// a short option uncovered is refused, whatever its size. The rule needs
// quantities, right and expiry only, so a book without Greeks is judged the
// same. An order that leaves the cover standing, or leaves no more uncovered
// than before, is not this rule's.
func TestAHandPlacedOrderNeverUncoversAShortOption(t *testing.T) {
	t.Parallel()
	leg := func(conID int, right, expiry string, qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYNB", SecType: rpc.SecTypeOption, ConID: conID, Currency: "EUR", Quantity: qty, Multiplier: 100, Expiry: expiry, Strike: 75, Right: right}
	}
	book := func(shares float64, options ...rpc.PositionView) *rpc.PositionsResult {
		pos := deltaTestPositions()
		pos.Stocks = pos.Stocks[1:]
		if shares != 0 {
			pos.Stocks = append(pos.Stocks, rpc.PositionView{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Currency: "EUR", Quantity: shares, Multiplier: 1})
		}
		pos.Options = options
		return pos
	}
	sell := func(conID int, right string, qty int) rpc.OrderDraft {
		return deltaTestOptionDraft(conID, right, rpc.OrderActionSell, qty)
	}
	for _, tc := range []struct {
		name  string
		pos   *rpc.PositionsResult
		draft rpc.OrderDraft
		want  string
	}{
		{"the long leg of a bear put spread, two contracts, no Greeks on the book",
			book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			sell(deltaTestLongPuts, "P", 2), "would leave 2 short puts on SYNB uncovered"},
		{"one of two long legs", book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			sell(deltaTestLongPuts, "P", 1), "would leave 1 short put on SYNB uncovered"},
		{"the long leg of a call spread", book(0, leg(deltaTestLongCalls, "C", "20261218", 5), leg(deltaTestShortCalls, "C", "20261218", -5)),
			sell(deltaTestLongCalls, "C", 5), "would leave 5 short calls on SYNB uncovered"},
		{"the stock under covered calls", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 400), "would leave 2 short calls on SYNB uncovered"},
		{"stock sold down to what the calls need", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 200), ""},
		{"more long legs than short ones: the spare ones sell", book(0, leg(deltaTestLongCalls, "C", "20261218", 12), leg(deltaTestShortCalls, "C", "20261218", -8)),
			sell(deltaTestLongCalls, "C", 4), ""},
		{"a straddle's leg: nothing is sold against it", book(0, leg(deltaTestLongCalls, "C", "20261218", 3), leg(deltaTestLongPuts, "P", "20261218", 3)),
			sell(deltaTestLongCalls, "C", 3), ""},
		{"buying the short leg back", book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			deltaTestOptionDraft(deltaTestShortPuts, "P", rpc.OrderActionBuy, 2), ""},
		{"a long that expires before the short covered nothing, so its sale uncovers nothing",
			book(0, leg(deltaTestLongCalls, "C", "20261120", 8), leg(deltaTestShortCalls, "C", "20261218", -8)),
			sell(deltaTestLongCalls, "C", 8), ""},
		{"a long put while calls are sold against stock", book(800, leg(deltaTestShortCalls, "C", "20261218", -8), leg(deltaTestLongPuts, "P", "20261218", 4)),
			sell(deltaTestLongPuts, "P", 4), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := uncoveredShortBlocker(tc.pos, deltaTestScope, tc.draft)
			switch {
			case tc.want == "" && b != nil:
				t.Fatalf("refused: %s", b.Message)
			case tc.want != "" && (b == nil || b.Code != previewUncoveredShortCode || !strings.Contains(b.Message, tc.want) || b.Action == ""):
				t.Fatalf("blocker = %+v, want %q with a next step", b, tc.want)
			}
		})
	}

	// A combo closes both legs at once and is judged by the strategy path.
	combo, _ := deltaTestStrategyDraft(2, deltaTestLeg(deltaTestLongPuts, 1, rpc.OrderActionSell, 2, 2), deltaTestLeg(deltaTestShortPuts, -1, rpc.OrderActionBuy, 2, -2))
	if b := uncoveredShortBlocker(book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)), deltaTestScope, combo); b != nil {
		t.Fatalf("a combo close was refused: %s", b.Message)
	}
	// Positions that are not current, or another account's, cannot show the
	// cover: the sale waits for a current read.
	stale := book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2))
	stale.Authority = nil
	if b := uncoveredShortBlocker(stale, deltaTestScope, sell(deltaTestLongPuts, "P", 2)); b == nil || !strings.Contains(b.Message, "preview again") {
		t.Fatalf("positions that are not current: %+v, want a refusal that asks for a new preview", b)
	}
}
