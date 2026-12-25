// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// LongBound is a volatility-free bound on a long option the
// evaluator cannot price.
type LongBound struct {
	Premium    float64
	RiskAnnual float64
	GapLoss    float64
	GapCap     float64
	Breached   bool
}

// LongOptionBound bounds a long option the evaluator cannot price
// (a limit below intrinsic value, an expiry reached, an implied volatility
// that does not solve) without a volatility, in the evaluator's own terms.
//
// Risk: the leg's one-day P&L in scenario k is V(S_k)·fx_k − V(S)·fx, and
// its spread over the scenarios is the spread of V(S_k)·fx_k: the decay is
// the same shift in every scenario. A vanilla option's price moves at most
// as much as its underlying (1-Lipschitz in spot) and is worth at most the
// spot (a call) or the strike (a put), so the spread is at most
// units × the largest rate × the root mean square of the underlying's
// daily moves, plus that largest value × the root mean square of the
// rate's daily relative moves. By the triangle inequality the book's
// annualised risk grows by at most √252 times that.
//
// Gap: an option bought at a limit loses at most what is paid for it, its
// premium at the limit, so the underlying's gap loss grows by at most that
// premium.
//
// Coarse, and only ever above the truth.
func LongOptionBound(draft rpc.OrderDraft, book mandate.Input, standing *mandate.Verdict) (LongBound, string) {
	var b LongBound
	if standing == nil || standing.Risk == nil || standing.Stresses == nil {
		return b, "the standing verdict carries no risk to add the bound to"
	}
	sym := wording.Code(draft.Contract.Symbol)
	ccy := wording.Code(draft.Contract.Currency)
	spot := 0.0
	for _, l := range book.Legs {
		if l.Underlying == sym && l.Spot > 0 {
			spot = l.Spot
			if ccy == "" {
				ccy = wording.Code(l.Currency)
			}
		}
	}
	returnsKey := mandate.ReturnsSeries(sym, ccy)
	series, ok := book.Series[returnsKey]
	if !ok || len(series.Closes) < mandate.Closes {
		return b, "no decision-grade daily history for " + sym
	}
	if spot <= 0 && returnsKey == sym {
		spot = series.Closes[len(series.Closes)-1]
	}
	if spot <= 0 {
		return b, "no price for " + sym
	}
	// rms of the relative daily moves over the last mandate.Scenarios
	// returns, and the largest factor a move reached.
	moves := func(closes []float64) (rms, maxFactor float64) {
		closes = closes[len(closes)-mandate.Closes:]
		maxFactor, ss := 1.0, 0.0
		for i := 1; i < len(closes); i++ {
			r := closes[i]/closes[i-1] - 1
			ss += r * r
			maxFactor = math.Max(maxFactor, 1+r)
		}
		return math.Sqrt(ss / float64(len(closes)-1)), maxFactor
	}
	priceRMS, _ := moves(series.Closes)
	fx, fxRMS, fxMax := 1.0, 0.0, 1.0
	if ccy != "" && ccy != wording.Code(book.BaseCurrency) {
		rate, ok := book.FXNow[ccy]
		fxSeries, okSeries := book.FX[ccy]
		if !ok || !(rate > 0) || !okSeries || len(fxSeries.Closes) < mandate.Closes {
			return b, "no " + book.BaseCurrency + "/" + ccy + " exchange rate with its history"
		}
		fx = rate
		fxRMS, fxMax = moves(fxSeries.Closes)
	}
	mult := float64(draft.Contract.Multiplier)
	if mult <= 0 {
		mult = 100
	}
	units := float64(draft.Quantity) * mult
	worth := spot // a call is worth at most the spot
	if strings.EqualFold(strings.TrimSpace(draft.Contract.Right), "P") {
		worth = draft.Contract.Strike // a put at most the strike
	}
	if !(worth > 0) {
		return b, "incomplete option terms"
	}
	spread1D := units*fx*fxMax*spot*priceRMS + units*worth*fx*fxMax*fxRMS
	b.Premium = units * draft.LimitPrice * fx
	b.RiskAnnual = standing.Risk.SDAnnualBase + math.Sqrt(mandate.Scenarios)*spread1D
	b.GapCap = standing.Stresses.GapCapBase
	for _, u := range standing.Underlyings {
		if u.Underlying == sym {
			b.GapLoss, b.GapCap, b.Breached = u.GapLossBase, u.GapCapBase, u.GapBreach
		}
	}
	b.GapLoss += b.Premium
	return b, ""
}

// OrderLeg prices an order as a leg of the kept book: a stock at the
// held line's spot (else, for a name not held, its last decision-grade
// close, else the order's limit), an option at the held contract's terms
// and IV, or, for a contract not held, at the volatility its limit price
// implies on the underlying's spot (held, else its last decision-grade
// close). False when the addition cannot be priced without a guess.
func OrderLeg(draft rpc.OrderDraft, in *mandate.Input) (mandate.Leg, bool) {
	qty := float64(draft.Quantity)
	if strings.EqualFold(draft.Action, rpc.OrderActionSell) {
		qty = -qty
	}
	sym := OrderUnderlying(draft)
	ccy := wording.Code(draft.Contract.Currency)
	id := ""
	if draft.Contract.ConID > 0 {
		id = fmt.Sprintf("con:%d", draft.Contract.ConID)
	}
	var held *mandate.Leg
	var underlyingSpot float64
	for i := range in.Legs {
		l := &in.Legs[i]
		if id != "" && l.ID == id {
			held = l
		}
		if l.Underlying == sym && l.Spot > 0 {
			underlyingSpot = l.Spot
			if ccy == "" {
				ccy = l.Currency
			}
		}
	}
	if ccy != "" && ccy != strings.ToUpper(in.BaseCurrency) {
		if _, ok := in.FXNow[ccy]; !ok {
			return mandate.Leg{}, false
		}
	}
	if underlyingSpot <= 0 {
		// A name the book does not hold: its last decision-grade close.
		if series, ok := in.Series[sym]; ok && len(series.Closes) > 0 {
			underlyingSpot = series.Closes[len(series.Closes)-1]
		}
	}
	line := orderLine{id: id, sym: sym, ccy: ccy, qty: qty, held: held, underlyingSpot: underlyingSpot}
	switch strings.ToUpper(draft.Contract.SecType) {
	case "STK", "ETF":
		return line.stockLeg(draft)
	case "OPT":
		return line.optionLeg(draft, in)
	case "FUT":
		return line.indexFutureLeg(draft)
	}
	return mandate.Leg{}, false
}

// orderLine is an order's place in the kept book: its leg id (empty
// without a contract id), its signed quantity, the held leg of the same
// contract and the underlying's spot, zero when neither is known.
type orderLine struct {
	id, sym, ccy   string
	qty            float64
	held           *mandate.Leg
	underlyingSpot float64
}

// stockLeg prices a stock or ETF order at the held line's spot, else the
// underlying's, else the order's limit.
func (o orderLine) stockLeg(draft rpc.OrderDraft) (mandate.Leg, bool) {
	spot := o.underlyingSpot
	if o.held != nil && o.held.Kind == mandate.KindStock {
		spot = o.held.Spot
	}
	if spot <= 0 {
		spot = draft.LimitPrice
	}
	if spot <= 0 || o.qty == 0 {
		return mandate.Leg{}, false
	}
	id := o.id
	if id == "" {
		id = "order:" + o.sym
	}
	if o.held != nil {
		id = o.held.ID
	}
	return mandate.Leg{ID: id, Symbol: o.sym, Underlying: o.sym, Kind: mandate.KindStock, Quantity: o.qty, Multiplier: 1, Currency: o.ccy, Spot: spot}, true
}

// optionLeg prices an option order at the held contract's terms and IV, else
// at the volatility its limit implies on the underlying's spot.
func (o orderLine) optionLeg(draft rpc.OrderDraft, in *mandate.Input) (mandate.Leg, bool) {
	premium := o.premiumPerUnitBase(draft, in)
	if o.held != nil && o.held.Kind == mandate.KindOption && o.held.IV != nil {
		leg := *o.held
		leg.Quantity, leg.LossPerUnitBase, leg.LossUnknown = o.qty, premium, ""
		return leg, true
	}
	right := strings.ToUpper(strings.TrimSpace(draft.Contract.Right))
	mult := float64(draft.Contract.Multiplier)
	if mult <= 0 {
		mult = 100
	}
	t := yearsToExpiry(draft.Contract.Expiry, in.Now)
	if o.underlyingSpot <= 0 || draft.Contract.Strike <= 0 || (right != "C" && right != "P") || draft.LimitPrice <= 0 || t <= 0 || o.qty == 0 {
		return mandate.Leg{}, false
	}
	iv, ok := mandate.ImpliedVolatility(right == "C", draft.LimitPrice, o.underlyingSpot, draft.Contract.Strike, t)
	if !ok {
		return mandate.Leg{}, false
	}
	id := o.id
	if id == "" {
		id = fmt.Sprintf("order:%s:%s:%g:%s", o.sym, draft.Contract.Expiry, draft.Contract.Strike, right)
	}
	return mandate.Leg{ID: id, Symbol: fmt.Sprintf("%s %s %g %s", o.sym, draft.Contract.Expiry, draft.Contract.Strike, right), Underlying: o.sym, Kind: mandate.KindOption,
		Quantity: o.qty, Multiplier: mult, Currency: o.ccy, Spot: o.underlyingSpot, Right: right, Strike: draft.Contract.Strike, TimeToExpiryYears: t, IV: &iv, LossPerUnitBase: premium}, true
}

// premiumPerUnitBase is a buy's premium at its limit, the loss each contract
// adds (multiplier × limit, in base currency); a sale adds none.
func (o orderLine) premiumPerUnitBase(draft rpc.OrderDraft, in *mandate.Input) float64 {
	premium := 0.0
	if o.qty > 0 && draft.LimitPrice > 0 {
		mult := float64(draft.Contract.Multiplier)
		if mult <= 0 {
			mult = 100
		}
		fx := 1.0
		if o.ccy != "" && o.ccy != strings.ToUpper(in.BaseCurrency) {
			fx = in.FXNow[o.ccy]
		}
		premium = draft.LimitPrice * mult * fx
	}
	return premium
}

// indexFutureLeg prices the mandate's own linear index line (MES FUT) at its
// multiplier and the held contract's mark, else the order's limit; no other
// future is priced.
func (o orderLine) indexFutureLeg(draft rpc.OrderDraft) (mandate.Leg, bool) {
	mult := float64(draft.Contract.Multiplier)
	spot := draft.LimitPrice
	if o.held != nil && mandate.IsIndexFuture(*o.held) && o.held.Spot > 0 {
		spot = o.held.Spot
	}
	if !bookdelta.IsIndexFutureContract(draft.Contract) || mult <= 0 || spot <= 0 || o.qty == 0 {
		return mandate.Leg{}, false
	}
	id := o.id
	if id == "" {
		id = "order:" + mandate.MicroSP500Future
	}
	if o.held != nil {
		id = o.held.ID
	}
	return mandate.Leg{ID: id, Symbol: nonEmptyString(draft.Contract.LocalSymbol, "MES "+draft.Contract.Expiry), Underlying: mandate.MicroSP500Future, Kind: mandate.KindStock,
		Quantity: o.qty, Multiplier: mult, Currency: o.ccy, Spot: spot}, true
}

// OrderUnderlying is the mandate's underlying key of an order's
// contract: the index future's own key (moved by SPY's returns), else its
// symbol.
func OrderUnderlying(draft rpc.OrderDraft) string {
	if bookdelta.IsIndexFutureContract(draft.Contract) {
		return mandate.MicroSP500Future
	}
	return wording.Code(draft.Contract.Symbol)
}
