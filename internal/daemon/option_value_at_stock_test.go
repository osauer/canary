// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
)

// A held option is last priced at its own session's close, while its stock
// trades before the open and after the close. The positions read values the
// option at that stock price so the owner sees what the line is worth before
// its market opens.

func valueAtStockTestRow(right string) rpc.PositionView {
	iv := 0.60
	return rpc.PositionView{
		Symbol: "ACME", SecType: rpc.SecTypeOption, Currency: "USD",
		Expiry: "20300111", Strike: 100, Right: right,
		Quantity: 10, Multiplier: 100, Mark: 2.50, IV: &iv,
	}
}

func valueAtStockTestNow(t *testing.T) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Four days before the expiry's close, at 08:00 New York.
	return time.Date(2030, 1, 7, 8, 0, 0, 0, loc)
}

func TestOptionValueAtStockPricesAHeldCallBeforeTheOpen(t *testing.T) {
	now := valueAtStockTestNow(t)
	at := now.Add(-time.Minute)
	got := optionValueAtStock(valueAtStockTestRow("C"), optionStockQuote{price: 104, at: at, phase: "pre_market"}, now)
	if got == nil || got.Value == nil || got.Unavailable != "" {
		t.Fatalf("a call with a pre-market stock price and a volatility must be valued, got %+v", got)
	}
	if got.StockPrice != 104 || !got.StockPriceAt.Equal(at) || got.StockPhase != "pre_market" {
		t.Fatalf("the block must carry the stock price it was valued at with its clock and phase, got %+v", got)
	}
	if *got.Value <= 4 || *got.Value >= 104 {
		t.Fatalf("a call's value lies above its intrinsic 4.00 and below the stock, got %.4f", *got.Value)
	}
	if got.Change == nil || math.Abs(*got.Change-(*got.Value-2.50)) > 1e-9 {
		t.Fatalf("change is the value less the mark, got %+v", got)
	}
	if got.ChangeMoney == nil || math.Abs(*got.ChangeMoney-10*100*(*got.Value-2.50)) > 1e-6 {
		t.Fatalf("change in money is change times quantity and multiplier, got %+v", got)
	}
	if got.Model == "" || got.IV == nil || *got.IV != 0.60 {
		t.Fatalf("a model value names its model and the volatility it used, got %+v", got)
	}
}

func TestOptionValueAtStockMovesWithTheStock(t *testing.T) {
	now := valueAtStockTestNow(t)
	value := func(right string, price float64) float64 {
		t.Helper()
		got := optionValueAtStock(valueAtStockTestRow(right), optionStockQuote{price: price, at: now, phase: "pre_market"}, now)
		if got == nil || got.Value == nil {
			t.Fatalf("%s at %.2f not valued: %+v", right, price, got)
		}
		return *got.Value
	}
	if !(value("C", 96) < value("C", 100) && value("C", 100) < value("C", 104)) {
		t.Fatal("a call is worth more at a higher stock price")
	}
	if !(value("P", 96) > value("P", 100) && value("P", 100) > value("P", 104)) {
		t.Fatal("a put is worth more at a lower stock price")
	}
	// With no rate and no dividend in the model, call less put is stock less strike.
	if d := value("C", 104) - value("P", 104); math.Abs(d-4) > 1e-6 {
		t.Fatalf("call less put at 104 against a 100 strike must be 4.00, got %.6f", d)
	}
}

func TestOptionValueAtStockIsAbsentWhileTheOptionsOwnMarketIsOpen(t *testing.T) {
	now := valueAtStockTestNow(t)
	for _, phase := range []string{"regular", "closed", ""} {
		if got := optionValueAtStock(valueAtStockTestRow("C"), optionStockQuote{price: 104, at: now, phase: phase}, now); got != nil {
			t.Fatalf("phase %q: the option's own mark is the value, no model block; got %+v", phase, got)
		}
	}
	elsewhere := valueAtStockTestRow("C")
	elsewhere.Currency = "EUR"
	if got := optionValueAtStock(elsewhere, optionStockQuote{price: 104, at: now, phase: "pre_market"}, now); got != nil {
		t.Fatalf("only a US option's expiry close and sessions are known: no block, got %+v", got)
	}
	if got := optionValueAtStock(valueAtStockTestRow("C"), optionStockQuote{}, now); got != nil {
		t.Fatalf("no stock price read: no block, got %+v", got)
	}
}

func TestOptionValueAtStockSaysWhyItCannotValue(t *testing.T) {
	now := valueAtStockTestNow(t)
	quote := optionStockQuote{price: 104, at: now, phase: "post_market"}

	noVol := valueAtStockTestRow("C")
	noVol.IV = nil
	if got := optionValueAtStock(noVol, quote, now); got == nil || got.Value != nil || got.Unavailable == "" || got.StockPrice != 104 {
		t.Fatalf("without a volatility the block carries the stock price and a reason, never a value: %+v", got)
	}

	expired := valueAtStockTestRow("C")
	expired.Expiry = "20300104"
	if got := optionValueAtStock(expired, quote, now); got == nil || got.Value != nil || got.Unavailable == "" {
		t.Fatalf("past its expiry the block carries a reason, never a value: %+v", got)
	}

	noMark := valueAtStockTestRow("C")
	noMark.Mark = 0
	got := optionValueAtStock(noMark, quote, now)
	if got == nil || got.Value == nil || got.Change != nil || got.ChangeMoney != nil {
		t.Fatalf("without a mark the value stands and the change is absent, never measured from zero: %+v", got)
	}
}

func TestFillOptionValueAtStockReadsTheStockRowOrTheUnderlyingQuote(t *testing.T) {
	now := valueAtStockTestNow(t)
	at := now.Add(-time.Minute)
	price := 104.0
	stocks := []rpc.PositionView{{Symbol: "ACME", SecType: "STK", Currency: "USD", QuotePrice: &price, TradeAt: at, TradePhase: "pre_market"}}
	other := valueAtStockTestRow("C")
	other.Symbol = "BOLT"
	options := []rpc.PositionView{valueAtStockTestRow("C"), other}

	s := &Server{}
	s.rememberOptionStockQuote(mustUnderlyingKey(t, other), rpc.Quote{QuotePrice: new(51.0), TradeAt: at, TradePhase: "pre_market"}, now)
	s.fillOptionValueAtStock(stocks, options, now)

	if options[0].AtStockPrice == nil || options[0].AtStockPrice.StockPrice != 104 {
		t.Fatalf("an option whose stock is also held is valued at the stock row's price: %+v", options[0].AtStockPrice)
	}
	if options[1].AtStockPrice == nil || options[1].AtStockPrice.StockPrice != 51 {
		t.Fatalf("an option-only name is valued at the underlying quote the read took: %+v", options[1].AtStockPrice)
	}

	// A quote older than the read's tolerance is not a current price.
	stale := []rpc.PositionView{other}
	s.fillOptionValueAtStock(nil, stale, now.Add(optionStockQuoteMaxAge+time.Minute))
	if stale[0].AtStockPrice != nil {
		t.Fatalf("an old underlying quote must not value the option: %+v", stale[0].AtStockPrice)
	}
}

func mustUnderlyingKey(t *testing.T, row rpc.PositionView) string {
	t.Helper()
	_, key := optionUnderlyingCloseContract(row)
	if key == "" {
		t.Fatal("no underlying key for the test row")
	}
	return key
}

// The model starts from the option's own last price: at the stock's closing
// price and the closing time it returns the mark, so the change it reports
// is the stock's move and the time passed, never the model's own bias.
func TestOptionValueAtStockIsCalibratedToTheOptionsLastPrice(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Monday 30 November 2026 closed at 16:00; the read is Tuesday 08:00.
	closeAt := time.Date(2026, 11, 30, 16, 0, 0, 0, loc)
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, loc)
	row := valueAtStockTestRow("C")
	row.Expiry = "20261204"
	row.Mark = 3.40 // not what the row's own volatility gives at 100

	same := optionValueAtStock(row, optionStockQuote{price: 100, at: closeAt, phase: "post_market", regularClose: 100, regularCloseAt: closeAt}, closeAt)
	if same == nil || same.Value == nil || math.Abs(*same.Value-3.40) > 0.005 || same.Change == nil || math.Abs(*same.Change) > 0.005 {
		t.Fatalf("at the closing stock price and time the value is the mark and the change nothing: %+v", same)
	}
	if same.Model != optionValueAtStockModelCalibrated || same.IV == nil || *same.IV == 0.60 {
		t.Fatalf("a calibrated value names its model and the volatility solved from the mark: %+v", same)
	}

	later := optionValueAtStock(row, optionStockQuote{price: 100, at: now, phase: "pre_market", regularClose: 100, regularCloseAt: closeAt}, now)
	if later == nil || later.Change == nil || *later.Change >= 0 {
		t.Fatalf("with the stock unchanged, the time passed since the close takes value off: %+v", later)
	}

	// A close the broker still reports from the session before the last one
	// is not the price the mark was struck beside.
	friday := time.Date(2026, 11, 27, 13, 0, 0, 0, loc)
	old := optionValueAtStock(row, optionStockQuote{price: 100, at: now, phase: "pre_market", regularClose: 104, regularCloseAt: friday}, now)
	if old == nil || old.Value == nil || old.Model != optionValueAtStockModel {
		t.Fatalf("an earlier session's close must not calibrate the model: %+v", old)
	}

	// Without the stock's close there is nothing to calibrate to: the row's
	// own volatility stands and the model says so.
	plain := optionValueAtStock(row, optionStockQuote{price: 100, at: now, phase: "pre_market"}, now)
	if plain == nil || plain.Value == nil || plain.Model != optionValueAtStockModel || plain.IV == nil || *plain.IV != 0.60 {
		t.Fatalf("without a close the row's volatility is used and named: %+v", plain)
	}
}
