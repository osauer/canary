// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// Futures. A future is not bought or sold for its face value: a fill moves no
// cash but its commission, the open gain or loss counts in the account's
// value as FuturesPNL, and a fill that closes contracts settles theirs in
// cash. It needs margin on its face value, long and short alike, and stands
// in no stock or gross position value. It trades in its own session, open
// until SetSession closes it, so an order can fill while the stock market is
// shut.
//
// EndDay settles every open gain into cash, as the exchange does each day;
// the account's value does not move. ExpireFuture ends a contract at a
// settlement price: its line is closed in cash, its working orders end, and
// it is no longer listed. Nothing expires by itself.
//
// Not modelled: overnight margin rates and the exchange's daily break.

const (
	// futureMarginRate is the margin on a future's face value (assumed; IBKR
	// sets it per contract and changes it with volatility).
	futureMarginRate = 0.10
	// futureFee is the commission of one micro contract, exchange and
	// regulatory fees included (assumed).
	futureFee = 0.62
)

// FutureRoot is a family of quarterly index futures. Price is its index's
// level: each listed month stands a little above the one before it.
type FutureRoot struct {
	Symbol, LongName string
	Multiplier       float64
	MinTick          float64
	Price            float64
	// number keeps the families' contract ids apart.
	number int
}

// MicroIndexFutures are CME's micro index futures, at invented levels that
// fit [Default]'s index: S&P 500 (MES), Nasdaq-100 (MNQ), Russell 2000 (M2K).
func MicroIndexFutures() []FutureRoot {
	return []FutureRoot{
		{Symbol: "MES", LongName: "SYNTHETIC MICRO S&P 500", Multiplier: 5, MinTick: 0.25, Price: 6000, number: 1},
		{Symbol: "MNQ", LongName: "SYNTHETIC MICRO NASDAQ-100", Multiplier: 2, MinTick: 0.25, Price: 21000, number: 2},
		{Symbol: "M2K", LongName: "SYNTHETIC MICRO RUSSELL 2000", Multiplier: 5, MinTick: 0.1, Price: 2200, number: 3},
	}
}

// listedQuarters is how many quarterly months of a family are listed.
const listedQuarters = 4

// FuturesBook is [Default] with the micro index futures listed as of now. The
// account holds none.
func FuturesBook(now time.Time) *Book {
	b := Default()
	b.ListMicroFutures(now)
	return b
}

// ListMicroFutures lists the next four quarterly months of every family in
// [MicroIndexFutures]. A month already listed keeps its price.
func (b *Book) ListMicroFutures(now time.Time) {
	for _, root := range MicroIndexFutures() {
		for i, expiry := range quarterlyExpiries(now, listedQuarters) {
			in := root.contract(expiry, i)
			if _, listed := b.instrument(in.ConID); !listed {
				b.AddInstrument(in)
			}
		}
	}
}

// contract is the family's month expiring at expiry, i months from the front.
func (r FutureRoot) contract(expiry time.Time, i int) Instrument {
	quarter := (int(expiry.Month()) - 1) / 3
	return Instrument{
		ConID:  940000 + r.number*1000 + (expiry.Year()%100)*4 + quarter,
		Symbol: r.Symbol, SecType: "FUT", Exchange: "CME", PrimaryExch: "", Currency: "USD",
		LocalSymbol: fmt.Sprintf("%s%c%d", r.Symbol, "HMUZ"[quarter], expiry.Year()%10), TradingClass: r.Symbol, LongName: r.LongName,
		MinTick: r.MinTick, Price: roundTo(r.Price*(1+0.005*float64(i+1)), r.MinTick), Spread: 2 * r.MinTick,
		Expiry: expiry.Format("20060102"), Multiplier: r.Multiplier,
	}
}

// quarterlyExpiries are the next n third Fridays of March, June, September
// and December after the day of now.
func quarterlyExpiries(now time.Time, n int) []time.Time {
	today := now.UTC().Truncate(24 * time.Hour)
	var out []time.Time
	for month := time.Date(today.Year(), 3, 1, 0, 0, 0, 0, time.UTC); len(out) < n; month = month.AddDate(0, 3, 0) {
		friday := month.AddDate(0, 0, (int(time.Friday)-int(month.Weekday())+7)%7+14)
		if friday.After(today) {
			out = append(out, friday)
		}
	}
	return out
}

// FutureConID finds the listed month of a family, front counted from 0.
func (b *Book) FutureConID(symbol string, front int) (int, bool) {
	listed := b.lookupContract(contractQuery{symbol: symbol, secType: "FUT"})
	slices.SortFunc(listed, func(x, y Instrument) int {
		if x.Expiry < y.Expiry {
			return -1
		}
		return 1
	})
	if front < 0 || front >= len(listed) {
		return 0, false
	}
	return listed[front].ConID, true
}

// settleFuturesLocked moves every future's open gain into cash.
func (b *Book) settleFuturesLocked() {
	for _, p := range b.pos {
		in := b.instr[p.ConID]
		if in == nil || !isFuture(*in) {
			continue
		}
		face := in.Price * multiplier(*in)
		b.cash[in.Currency] += (face - p.settled) * p.Quantity
		p.settled = face
	}
}

// ExpireFuture ends a listed future at its settlement price (its last price
// when zero): the line settles in cash and stays a zero row for the session,
// its working orders are cancelled, and the contract is no longer found.
//
// While the link is down (BreakLink) it expires at the restore.
func (s *Server) ExpireFuture(conID int, settlement float64) error {
	b := s.book
	if in, ok := b.instrument(conID); !ok || !isFuture(in) || in.Defunct {
		return fmt.Errorf("twssim: contract %d is not a listed future", conID)
	}
	if settlement < 0 {
		return fmt.Errorf("twssim: settlement price %g", settlement)
	}
	expire := func() {
		for _, o := range b.Orders() {
			if o.ConID != conID {
				continue
			}
			if ended, ok := s.endOrder(o.OrderID, "Cancelled"); ok {
				s.tell(ended.ClientID, orderStatusFrame(ended, 0))
				s.failTo(ended.ClientID, ended.OrderID, codeCancelled, "Order Canceled - reason:Contract expired")
			}
		}
		b.mu.Lock()
		in := b.instr[conID]
		if settlement > 0 {
			in.Price = settlement
		}
		b.settleFuturesLocked()
		if p := b.pos[conID]; p != nil {
			p.Quantity = 0
		}
		in.Defunct = true
		b.mu.Unlock()
		s.pushAccount()
	}
	if !s.deferWhileDown(expire) {
		expire()
	}
	return nil
}

func isFuture(in Instrument) bool { return in.SecType == "FUT" }

// futureSettles is the cash a fill moves: the gain or loss, against the
// value they were last settled at, of the contracts it closes. value is one
// contract's face value at the fill, settled the one already in cash.
func futureSettles(held, settled, signed, value float64) float64 {
	if held*signed >= 0 {
		return 0
	}
	closed := math.Min(math.Abs(held), math.Abs(signed))
	return math.Copysign(closed, held) * (value - settled)
}

// contractTerms are the expiry, strike, right and multiplier fields of a
// position or contract row: empty for a contract without them.
func contractTerms(in Instrument) (expiry, strike, right, mult string) {
	switch in.SecType {
	case "OPT":
		return in.Expiry, num(in.Strike), in.Right, num(multiplier(in))
	case "FUT":
		return in.Expiry, "0", "", num(multiplier(in))
	default:
		return in.Expiry, "0", in.Right, ""
	}
}
