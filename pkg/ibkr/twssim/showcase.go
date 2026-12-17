// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import "time"

// ShowcaseBook builds a deterministic synthetic portfolio for turnkey CLI and
// MCP evaluations without Interactive Brokers TWS or IB Gateway:
//   - multi-currency cash (USD + EUR + borrowed negative HKD) paired with a
//     SEHK lot-100 SYNH line and IDEALPRO FX quotes;
//   - an oversized SYNA equity line alongside a long 45P and a near-expiry
//     55C inside the exit runway so Rule 1 concentration/risk-reduction
//     proposals, Rule 5 expiry runway, and Rule 12 index-hedge attention all
//     surface real findings immediately;
//   - a grouped 15-lot SYNB bear put spread;
//   - full option chains on SYNA, SYNB, and SYNX;
//   - trending daily bars on SYN* and benchmark series for Edge and Regime.
func ShowcaseBook(now time.Time) *Book {
	b := OptionsBook(now)
	b.SetCash("USD", 50_000)
	b.SetCash("EUR", 12_000)
	b.SetFX("EUR", 1.085)
	b.SetCash("HKD", -8_260)

	for _, in := range []Instrument{
		{ConID: 900003, Symbol: "SYNC", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD", TradingClass: "SYNC", LongName: "SYNTHETIC C CORP", MinTick: 0.01, Price: 32, PriorClose: 31.65, Drift: 0.0009, Spread: 0.02},
		{ConID: 900004, Symbol: "SYND", SecType: "STK", Exchange: "SMART", PrimaryExch: "NYSE", Currency: "USD", TradingClass: "SYND", LongName: "SYNTHETIC D INC", MinTick: 0.01, Price: 75, PriorClose: 75.40, Drift: -0.0004, Spread: 0.02},
		{ConID: 900801, Symbol: "QQQ", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD", TradingClass: "QQQ", LongName: "SYNTHETIC TECH PROXY", MinTick: 0.01, Price: 512, PriorClose: 508.50, Drift: 0.0010, Spread: 0.02},
		{ConID: 900802, Symbol: "DIA", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD", TradingClass: "DIA", LongName: "SYNTHETIC DOW PROXY", MinTick: 0.01, Price: 441.50, PriorClose: 439.80, Drift: 0.0006, Spread: 0.02},
	} {
		b.AddInstrument(in)
	}

	updates := map[int]struct{ price, priorClose, drift float64 }{
		900001:   {50.00, 49.10, 0.0012},   // SYNA
		900002:   {120.00, 118.40, 0.0007}, // SYNB
		900601:   {600.00, 596.50, 0.0008}, // SYNX
		756733:   {604.50, 601.20, 0.0008}, // SPY
		43652089: {79.60, 79.45, 0.0002},   // HYG
		13455763: {17.80, 17.20, -0.0012},  // VIX
		47511905: {20.10, 19.70, -0.0005},  // VIX3M
		900203:   {91.40, 89.20, 0.0004},   // VVIX
		15016059: {151.40, 150.60, 0.0005}, // USD.JPY
		900701:   {82.50, 81.90, 0.0004},   // SYNH SEHK
	}
	b.mu.Lock()
	for id, u := range updates {
		if in := b.instr[id]; in != nil {
			in.Price = u.price
			in.PriorClose = u.priorClose
			in.Drift = u.drift
		}
	}
	b.now = func() time.Time { return now }
	b.mu.Unlock()

	exps := OptionExpiries(now)
	_ = b.ListOptions(900601, exps, []float64{540, 560, 580, 600, 620, 640})

	b.mu.Lock()
	b.now = nil
	b.mu.Unlock()

	b.SetPosition(900001, 1200, 42.0)
	if id, ok := b.OptionConIDFor(900001, exps[3], 55, "C"); ok {
		b.SetPosition(id, 2, 65)
	}
	if id, ok := b.OptionConIDFor(900001, exps[2], 45, "P"); ok {
		b.SetPosition(id, 1, 22)
	}
	if id, ok := b.OptionConIDFor(900001, exps[2], 60, "C"); ok {
		b.SetPosition(id, 1, 14)
	}
	if id, ok := b.OptionConIDFor(900001, exps[0], 55, "C"); ok {
		b.SetPosition(id, 1, 4)
	}
	b.SetPosition(900701, 100, 80.0)
	return b
}
