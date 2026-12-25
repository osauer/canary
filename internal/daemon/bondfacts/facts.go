// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"context"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// lookupWait is how long the facts wait for a line already
// being looked up; the classification has usually filled the cache.
const lookupWait = 100 * time.Millisecond

// scenarioBp is the parallel yield move the console shows.
const scenarioBp = 25.0

// currencyZone is the calendar zone of a currency's bills when the
// instrument's own session is unknown.
var currencyZone = map[string]string{"USD": "America/New_York", "EUR": "Europe/Berlin", "GBP": "Europe/London", "CAD": "America/Toronto"}

// Input is what one positions read hands every line's facts.
type Input struct {
	Dir         *bondline.Directory
	Records     *YieldRecords
	Views       []rpc.OrderView
	Events      orderbook.OrderEventRows
	Scope       stateio.BrokerScope
	Held        []rpc.PositionBond
	PolicyISINs []string
	Now         time.Time
}

// For states one line's facts.
func For(ctx context.Context, in Input, b *rpc.PositionBond, row rpc.PositionView) *rpc.BondFacts {
	f := &rpc.BondFacts{Currency: b.Currency, PriceConvention: rpc.BondPriceConventionPer100, ScenarioModel: rpc.BondScenarioModel}
	instrument := bondline.HeldBillInstrument(*b, b.Currency)
	today := marketcal.UTCDay(in.Now)
	maturity, err := time.Parse(time.DateOnly, b.Maturity)
	if err != nil || !maturity.After(today) {
		f.Unavailable = "the maturity is unknown or has passed"
		return f
	}
	days := marketcal.DaysUntil(today, maturity)

	// Face and what it pays at maturity.
	facePerUnit := 0.0
	if conv := bondline.ConventionOf(instrument); conv.FacePerUnit > 0 {
		facePerUnit = conv.FacePerUnit
	}
	face, faceSource := faceOf(b, row, facePerUnit)
	if face != nil {
		f.FaceValue, f.FaceSource = face, faceSource
		f.PaysAtMaturity = &rpc.BondMaturityPayment{Amount: *face, Currency: b.Currency, Date: b.Maturity, Days: days}
		if facePerUnit == 0 && b.Quantity != 0 {
			facePerUnit = *face / math.Abs(b.Quantity)
		}
	}

	// The quote and the price the facts are read at.
	line := quotedLine(ctx, in.Dir, b, row, instrument)
	quote, haveQuote := in.Dir.CachedQuote(b.ConID)
	if !haveQuote || quote.AsOf.Before(in.Now.Add(-bondline.QuoteTTL)) {
		in.Dir.RefreshQuoteDetached(line)
		if !haveQuote {
			f.QuoteNote = "quote requested; the next read carries it"
		}
	}
	if haveQuote {
		f.Bid, f.Ask, f.Last, f.Close = quote.Bid, quote.Ask, quote.Last, quote.Close
		f.QuoteAsOf, f.QuoteFresh = quote.AsOf, quote.Fresh
		if !quote.Fresh && quote.StaleReason != "" {
			f.QuoteNote = quote.StaleReason
		}
	}
	f.Mark = broker.Positive(b.Mark)
	switch {
	case f.Bid != nil:
		f.Price, f.PriceSource = f.Bid, rpc.BondPriceSourceBid
	case f.Mark != nil:
		f.Price, f.PriceSource = f.Mark, rpc.BondPriceSourceMark
	default:
		f.Unavailable = "no bid and no mark: the price is unknown"
		return f
	}
	price := *f.Price

	// Yield, the scenario and the change since the prior close.
	coupon := 0.0
	if b.Coupon != nil {
		coupon = *b.Coupon
	}
	if b.Class == rpc.BondClassBond && b.Coupon == nil {
		f.Unavailable = "the coupon is unknown, so no yield can be read"
		return f
	}
	model := yieldModel{class: b.Class, currency: b.Currency, coupon: coupon, maturity: maturity}
	y, err := model.yield(price, today)
	if err != nil {
		f.Unavailable = "the yield cannot be read: " + err.Error()
		return f
	}
	f.YieldPct, f.YieldBasis, f.YieldBasisNote = &y, model.basis(), model.basisNote()
	if face != nil {
		up, down, dv01 := model.scenario(*face, price, today)
		f.ValueChangeUp25Bp, f.ValueChangeDown25Bp, f.DV01 = &up, &down, &dv01
	}
	closeDay, closeNote := priorSessionDay(instrument, b.Currency, in.Now)
	f.PriorCloseDate, f.PriorCloseNote = closeDay.Format(time.DateOnly), closeNote
	switch {
	case f.Close == nil:
		f.YieldChangeUnavailable = "the broker sent no prior close"
	default:
		if closeYield, err := model.yield(*f.Close, closeDay); err != nil {
			f.YieldChangeUnavailable = "the yield at the prior close cannot be read: " + err.Error()
		} else {
			f.PriorCloseYieldPct = &closeYield
			f.YieldChangeBp = new((y - closeYield) * 100)
		}
	}

	// Since purchase.
	if face == nil {
		f.SincePurchaseUnavailable = "the face value is unknown"
		return f
	}
	purchase := purchaseLots(in, b, row, facePerUnit, *face)
	f.Purchase = purchase.view(model, maturity)
	if purchase.source == "" {
		f.SincePurchaseUnavailable = purchase.note
		return f
	}
	pnl := &rpc.BondPnLSplit{Currency: b.Currency, Scope: rpc.BondPnLScopeCleanPrice}
	f.PnL = pnl
	if len(purchase.lots) == 0 {
		// A price without a date: the broker's gain is the total and
		// nothing more can be split.
		pnl.Total, pnl.TotalSource = row.UnrealizedPnL, rpc.BondPnLTotalSourceBroker
		pnl.SpreadUnavailable = nonEmptyString(benchmarkStaticReason(b.Class, instrument), "the purchase date is unknown")
		f.SincePurchaseUnavailable = purchase.note
		return f
	}
	bench := benchmarkFor(ctx, in, b, instrument, maturity, model, today)
	pnl.Benchmark = bench.view
	benchNow := bench.yieldNow
	if bench.view != nil && bench.view.YieldPct != nil {
		bench.view.SpreadBpNow = new((y - *bench.view.YieldPct) * 100)
	}
	lots := purchase.lots
	if benchNow != nil {
		lots = in.Records.benchmarkAtPurchase(b.ConID, lots, bench)
	}
	split, err := model.split(lots, price, today, benchNow)
	if err != nil {
		f.PnL = nil
		f.SincePurchaseUnavailable = "the gain cannot be split: " + err.Error()
		return f
	}
	pnl.Total, pnl.TotalSource = split.Total, rpc.BondPnLTotalSourceLots
	pnl.Carry, pnl.Rates, pnl.Spread = &split.Carry, &split.Rates, split.Spread
	f.Purchase.YieldPct = &split.PurchaseYieldPct
	if pnl.Spread == nil {
		pnl.SpreadUnavailable = nonEmptyString(bench.unavailable, "no benchmark yield is on record for the purchase date")
	}
	// The record for today: the line's yield and, when read, the benchmark's.
	if b.Class == rpc.BondClassBill {
		in.Records.note(b.ConID, today, yieldRecord{Date: today.Format(time.DateOnly), YieldPct: y, Basis: f.YieldBasis,
			BenchmarkConID: bench.conID, BenchmarkISIN: bench.isin, BenchmarkYieldPct: benchNow})
	}
	return f
}

// faceOf is the line's face value: quantity × the instrument's face per
// unit, else the broker's market value over its mark (a line whose unit
// Canary does not know). Nil when neither can be read.
func faceOf(b *rpc.PositionBond, row rpc.PositionView, facePerUnit float64) (*float64, string) {
	if facePerUnit > 0 && b.Quantity != 0 {
		return new(math.Abs(b.Quantity) * facePerUnit), rpc.BondFaceSourceQuantityUnit
	}
	if b.Mark > 0 && row.MarketValue != 0 {
		return new(math.Abs(row.MarketValue) * 100 / b.Mark), rpc.BondFaceSourceMarketValue
	}
	return nil, ""
}

// quotedLine is the line a quote is read for: the directory's when it
// has one, else the position's own identity (contract id, type, currency).
func quotedLine(ctx context.Context, dir *bondline.Directory, b *rpc.PositionBond, row rpc.PositionView, instrument string) ibkrlib.BondContractDetails {
	if dir != nil && b.ConID > 0 {
		lines, err := dir.Lookup(ctx, ibkrlib.BondContractRequest{ConID: b.ConID, Currency: b.Currency, SecTypes: bondline.HeldSecTypes(row.SecType, instrument)}, lookupWait)
		if err == nil {
			if line, _, err := bondline.Pick(lines, b.Currency, b.ConID); err == nil {
				return line
			}
		}
	}
	line := ibkrlib.BondContractDetails{ConID: b.ConID, Symbol: b.Symbol, SecType: ibkrlib.BillOrBondSecType(row.SecType), Currency: b.Currency, SecIDs: map[string]string{}}
	if b.ISIN != "" {
		line.SecIDs[ibkrlib.BondIdentifierISIN] = b.ISIN
	}
	if b.CUSIP != "" {
		line.SecIDs[ibkrlib.BondIdentifierCUSIP] = b.CUSIP
	}
	return line
}

// priorSessionDay is the weekday before today in the line's calendar
// zone: the day the broker's prior close belongs to. Exchange holidays are
// not checked, and the note says so.
func priorSessionDay(instrument, currency string, now time.Time) (time.Time, string) {
	zone := bondline.ConventionOf(instrument).TimeZone
	if zone == "" {
		zone = currencyZone[wording.Code(currency)]
	}
	loc := time.UTC
	if zone != "" {
		if l, err := time.LoadLocation(zone); err == nil {
			loc = l
		}
	}
	local := now.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		day = day.AddDate(0, 0, -1)
	}
	return day, "the prior weekday's close as the broker sent it; exchange holidays are not checked"
}
