// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package edge

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/flexstmt"
	"github.com/osauer/canary/v4/internal/mandate"
	"github.com/osauer/canary/v4/internal/rpc"
)

// The level replay in money: every result of a stock-day valued on the calls
// the owner held on the stock, beside the stock. Readings fixed before the
// first run on his sessions:
//
//   - A recorded option price is the statement's mark, a trade's closing
//     price or the recorder's mid of that contract on that session, in that
//     order. An end value is recorded when every held contract has one.
//   - The option's price at the moment is always modelled: Black-Scholes at
//     the moment's stock price with the volatility backed out of the
//     contract's recorded price at the prior session's close (rate zero).
//   - A price during the session, and an end value at that session's close
//     that is not recorded, is the price at the moment plus the option's
//     delta at the moment times the stock's move since, never below zero.
//     The delta is that model's. Within one session the time left does not
//     change (the day count is calendar days), so the line leaves out only
//     the curve, and the sales and the close are priced alike.
//   - An end value on a later session that is not recorded is Black-Scholes
//     at that session's stock close with the time left to expiry then and
//     the volatility the model priced the moment with (rate zero, no
//     dividend, calendar days over 365, as the volatility was solved). A
//     contract without such a volatility leaves the value unpriced.
//   - A contract on or after its expiry day without a recorded price is
//     worth its intrinsic value at the stock's close on its expiry day; a
//     run without that close leaves the value unpriced.
//   - A day whose held calls have no recorded price at the prior close, or
//     a price no volatility explains, has no option result and is counted.
//   - A percentage of a small premium is fragile, and a mean of such
//     percentages gives a few cents of premium the weight of the largest
//     position. The insurance rows therefore also carry the figures
//     weighted by the calls' value at the moment, and medians.
//
// Nothing here changes a version: the option figure is the version's own
// sales and buys put through the option's price.

// LevelClose is one later session's daily close.
type LevelClose struct {
	Day   string
	Close float64
}

type levelOptContract struct {
	conid  int64
	symbol string
	strike float64
	expiry string
	// weight is contracts times multiplier.
	weight float64
}

type levelOptFill struct {
	conid  int64
	at     time.Time
	qty    float64 // signed: a buy is positive
	price  float64
	weight float64 // qty times multiplier, signed
	// order is the broker's order the execution belongs to; opening marks
	// a buy that opens; lifecycle an expiry, exercise or assignment.
	order     string
	opening   bool
	lifecycle bool
}

// LevelOptionBook is the option evidence the replay prices from: the long
// calls held at each statement day's close, every recorded price of a
// contract by day, and the owner's option trades by underlying and day.
type LevelOptionBook struct {
	held  map[string]map[string][]levelOptContract
	marks map[int64]map[string]float64
	fills map[string]map[string][]levelOptFill
	meta  map[int64]levelOptContract
	// stated is each statement day's option quantities times multiplier by
	// contract, short ones too: what a day's trades are reconciled against.
	stated map[string]map[int64]float64
}

// NewLevelOptionBook reads the statements and the recorder's quotes.
func NewLevelOptionBook(statements []flexstmt.Statement, chain []RecordedOptionMark) (*LevelOptionBook, error) {
	ev, err := collectEvidence(statements)
	if err != nil {
		return nil, err
	}
	b := &LevelOptionBook{held: map[string]map[string][]levelOptContract{}, marks: map[int64]map[string]float64{}, fills: map[string]map[string][]levelOptFill{}, meta: map[int64]levelOptContract{}, stated: map[string]map[int64]float64{}}
	instruments := levelOptInstruments{}
	for _, item := range ev.instruments {
		instruments[item.ConID] = item
	}
	lifecycle := levelLifecycleTrades(ev)
	// The statement's mark, a trade's closing price and a recorder quote are
	// recorded in this order: the first price of a contract and day stays.
	b.addSnapshots(statements, instruments)
	b.addFills(ev.trades, instruments, lifecycle)
	b.addTradeCloses(ev.trades, lifecycle)
	b.addQuotes(chain)
	return b, nil
}

// levelOptInstruments is the statements' instruments by contract id.
type levelOptInstruments map[int64]flexstmt.Instrument

// call returns the contract of a long-call row, and its underlying.
func (instruments levelOptInstruments) call(conid int64, underlying string, mult *float64) (levelOptContract, string, bool) {
	inst, ok := instruments[conid]
	if !ok || optionPutCall(inst.PutCall) != "call" || inst.Strike == nil || *inst.Strike <= 0 || optionExpiry(inst.Expiry) == "" {
		return levelOptContract{}, "", false
	}
	m := 100.0
	for _, v := range []*float64{inst.Multiplier, mult} {
		if v != nil && *v > 0 {
			m = *v
		}
	}
	symbol := strings.ToUpper(firstNonEmpty(inst.UnderlyingSymbol, underlying))
	return levelOptContract{conid: conid, symbol: symbol, strike: *inst.Strike, expiry: optionExpiry(inst.Expiry), weight: m}, symbol, symbol != ""
}

// setMark records a contract's price on a day unless one is recorded already.
func (b *LevelOptionBook) setMark(conid int64, day string, price float64) {
	if price < 0 || math.IsNaN(price) || math.IsInf(price, 0) {
		return
	}
	if b.marks[conid] == nil {
		b.marks[conid] = map[string]float64{}
	}
	if _, ok := b.marks[conid][day]; !ok {
		b.marks[conid][day] = price
	}
}

// addSnapshots takes each statement day's option quantities and marks, and
// the calls held long at its close.
func (b *LevelOptionBook) addSnapshots(statements []flexstmt.Statement, instruments levelOptInstruments) {
	for day, rows := range replaySnapshots(statements) {
		b.stated[day] = map[int64]float64{}
		for _, row := range rows {
			if !strings.EqualFold(row.AssetClass, "OPT") {
				continue
			}
			if row.Quantity != nil {
				m := 100.0
				if row.Multiplier != nil && *row.Multiplier > 0 {
					m = *row.Multiplier
				}
				b.stated[day][row.ConID] += *row.Quantity * m
			}
			if row.MarkPrice != nil {
				b.setMark(row.ConID, day, *row.MarkPrice)
			}
			c, symbol, ok := instruments.call(row.ConID, row.UnderlyingSymbol, row.Multiplier)
			if !ok || row.Quantity == nil || *row.Quantity <= 0 {
				continue
			}
			b.meta[c.conid] = c
			c.weight *= *row.Quantity
			if b.held[day] == nil {
				b.held[day] = map[string][]levelOptContract{}
			}
			b.held[day][symbol] = append(b.held[day][symbol], c)
		}
	}
}

// levelLifecycleTrades returns the keys of the trades that an option event
// names: the contract's expiry, exercise or assignment, not an order of his.
func levelLifecycleTrades(ev evidence) map[string]bool {
	executed, lifecycle := map[string]bool{}, map[string]bool{}
	for _, trade := range ev.trades {
		if trade.TradeID != "" {
			executed[lifecycleTradeKey(trade.ConID, trade.TradeID)] = true
		}
	}
	for _, event := range ev.optionEvents {
		if key := lifecycleTradeKey(event.ConID, event.TradeID); event.TradeID != "" && executed[key] && optionCycleCloser(event.TransactionType) != "" {
			lifecycle[key] = true
		}
	}
	return lifecycle
}

// addFills takes the call executions by underlying and day: the statement's
// execution rows only, as the exit replay reads them.
func (b *LevelOptionBook) addFills(trades []flexstmt.Trade, instruments levelOptInstruments, lifecycle map[string]bool) {
	for _, trade := range trades {
		if !strings.EqualFold(trade.AssetClass, "OPT") || trade.Quantity == nil || trade.Price == nil || *trade.Price < 0 {
			continue
		}
		if trade.LevelOfDetail != "" && trade.LevelOfDetail != "EXECUTION" && trade.LevelOfDetail != "EXECUTIONS" {
			continue
		}
		c, symbol, ok := instruments.call(trade.ConID, trade.UnderlyingSymbol, trade.Multiplier)
		if !ok {
			continue
		}
		b.meta[c.conid] = c
		day := dayKey(tradeStatementDay(trade))
		qty := math.Abs(*trade.Quantity)
		if strings.HasPrefix(strings.ToUpper(trade.Side), "S") {
			qty = -qty
		}
		if qty == 0 {
			continue
		}
		if b.fills[symbol] == nil {
			b.fills[symbol] = map[string][]levelOptFill{}
		}
		b.fills[symbol][day] = append(b.fills[symbol][day], levelOptFill{conid: c.conid, at: trade.ExecutedAt, qty: qty, price: *trade.Price, weight: qty * c.weight,
			order:     firstNonEmpty(trade.BrokerOrderID, trade.OrderID, trade.TradeID, trade.RecordID),
			opening:   strings.Contains(strings.ToUpper(trade.OpenClose), "O"),
			lifecycle: trade.TradeID != "" && lifecycle[lifecycleTradeKey(trade.ConID, trade.TradeID)]})
	}
}

// addTradeCloses records the closing price a trade row states for a known
// call. An expiry, exercise or assignment states no market price.
func (b *LevelOptionBook) addTradeCloses(trades []flexstmt.Trade, lifecycle map[string]bool) {
	for _, trade := range trades {
		if trade.TradeID != "" && lifecycle[lifecycleTradeKey(trade.ConID, trade.TradeID)] {
			continue
		}
		if _, ok := b.meta[trade.ConID]; ok && trade.ClosePrice != nil && *trade.ClosePrice > 0 {
			b.setMark(trade.ConID, dayKey(tradeStatementDay(trade)), *trade.ClosePrice)
		}
	}
}

// addQuotes records the mid of each usable recorder quote for a known call,
// matched by contract id or else by its terms.
func (b *LevelOptionBook) addQuotes(chain []RecordedOptionMark) {
	byIdentity := map[string]int64{}
	for conid, c := range b.meta {
		byIdentity[replayIdentity(c.symbol, c.expiry, c.strike, "C")] = conid
	}
	for _, q := range chain {
		if q.Bid <= 0 || q.Ask < q.Bid || q.Day.IsZero() {
			continue
		}
		conid := q.ConID
		if _, ok := b.meta[conid]; !ok {
			conid, ok = byIdentity[replayIdentity(strings.ToUpper(q.Underlying), optionExpiry(q.Expiry), q.Strike, strings.ToUpper(q.Right))]
			if !ok {
				continue
			}
		}
		b.setMark(conid, dayKey(q.Day), (q.Bid+q.Ask)/2)
	}
}

// day returns the long calls held on a stock at the prior session's close
// and the owner's trades in the stock's calls on the session.
func (b *LevelOptionBook) day(symbol, prior, session string) ([]levelOptContract, []levelOptFill) {
	if b == nil {
		return nil, nil
	}
	return b.held[prior][symbol], b.fills[symbol][session]
}

func (b *LevelOptionBook) mark(conid int64, day string) (float64, bool) {
	if b == nil {
		return 0, false
	}
	v, ok := b.marks[conid][day]
	return v, ok
}

// levelOptLeg is one held contract priced at a moment.
type levelOptLeg struct {
	levelOptContract
	vol   float64
	price float64
	delta float64
}

// levelOptModel is the calls held on a stock, priced at a moment on day:
// the value at another stock price that session is each leg's price plus
// its delta times the move. closes is the stock's daily close by session,
// which an expired leg is valued at.
type levelOptModel struct {
	book   *LevelOptionBook
	legs   []levelOptLeg
	day    string
	spot   float64
	v0     float64
	closes map[string]float64
}

func levelYears(day, expiry string) float64 {
	return max(parseDay(expiry).Sub(parseDay(day)).Hours()/24, 0) / 365
}

// levelOptVols backs each held contract's volatility out of its recorded
// price on day at the stock's close then; false when a contract has no
// recorded price that day or no volatility prices it.
func (b *LevelOptionBook) levelOptVols(contracts []levelOptContract, day string, spot float64) ([]levelOptLeg, bool) {
	legs := make([]levelOptLeg, 0, len(contracts))
	for _, c := range contracts {
		price, ok := b.mark(c.conid, day)
		if !ok {
			return nil, false
		}
		vol, ok := mandate.ImpliedVolatility(true, price, spot, c.strike, levelYears(day, c.expiry))
		if !ok {
			return nil, false
		}
		legs = append(legs, levelOptLeg{levelOptContract: c, vol: vol})
	}
	return legs, len(legs) > 0
}

// levelOptModelAt prices the legs at spot on day. With recorded set, a leg
// with a recorded price that day takes it (an entry at a close); otherwise
// every price is the model's. The second value reports every leg recorded.
func (b *LevelOptionBook) levelOptModelAt(legs []levelOptLeg, day string, spot float64, recorded bool, closes map[string]float64) (*levelOptModel, bool) {
	m := &levelOptModel{book: b, legs: slices.Clone(legs), day: day, spot: spot, closes: closes}
	all := recorded
	for i := range m.legs {
		leg := &m.legs[i]
		t := levelYears(day, leg.expiry)
		leg.price = mandate.OptionPrice(true, spot, leg.strike, t, leg.vol)
		h := spot * 0.001
		leg.delta = (mandate.OptionPrice(true, spot+h, leg.strike, t, leg.vol) - mandate.OptionPrice(true, spot-h, leg.strike, t, leg.vol)) / (2 * h)
		if price, ok := b.mark(leg.conid, day); recorded && ok {
			leg.price = price
		} else {
			all = false
		}
		m.v0 += leg.weight * leg.price
	}
	if m.v0 <= 0 {
		return nil, false
	}
	return m, all
}

// at is the position's modelled value at a stock price during the session
// of the moment: the tangent at the moment. The time left is the same all
// session, so the line misses only the curve of a move within the day.
func (m *levelOptModel) at(spot float64) float64 {
	v := 0.0
	for _, leg := range m.legs {
		v += leg.weight * max(0, leg.price+leg.delta*(spot-m.spot))
	}
	return v
}

// legValue is one leg's value per unit on day at the stock's close then,
// whether it is modelled, and false when nothing prices it: its recorded
// price; on or after its expiry day its intrinsic value at the expiry day's
// close; on the moment's own session the tangent at the moment; on a later
// session Black-Scholes with the time left then and the moment's volatility.
// Dates are time.DateOnly strings, which order as the days do.
func (m *levelOptModel) legValue(leg levelOptLeg, day string, spot float64) (float64, bool, bool) {
	if price, ok := m.book.mark(leg.conid, day); ok {
		return price, false, true
	}
	switch {
	case leg.expiry == day:
		return max(0, spot-leg.strike), true, true
	case leg.expiry < day:
		close, ok := m.closes[leg.expiry]
		return max(0, close-leg.strike), true, ok
	case day == m.day:
		return max(0, leg.price+leg.delta*(spot-m.spot)), true, true
	case leg.vol <= 0:
		return 0, true, false
	}
	return mandate.OptionPrice(true, spot, leg.strike, levelYears(day, leg.expiry), leg.vol), true, true
}

// end is the position's value on a day at the stock's close then: recorded
// when every leg has a recorded price, else modelled leg by leg (legValue);
// false when a leg is unpriced.
func (m *levelOptModel) end(day string, spot float64) (float64, string, bool) {
	v, source := 0.0, rpc.EdgeLevelsRecorded
	for _, leg := range m.legs {
		price, modelled, ok := m.legValue(leg, day, spot)
		if !ok {
			return 0, "", false
		}
		if modelled {
			source = rpc.EdgeLevelsModelled
		}
		v += leg.weight * price
	}
	return v, source, true
}

// result values a version's sales and buys on the calls; nil when the close
// is unpriced, and no five-session figure when that is.
func (m *levelOptModel) result(sim levelSim, day string, close float64, day5 string, close5 *float64) *rpc.EdgeLevelsOptionPct {
	cash := 0.0
	for _, e := range sim.events {
		if e.Kind == "buy_back" {
			cash -= e.Fraction * m.at(e.Price)
		} else {
			cash += e.Fraction * m.at(e.Price)
		}
	}
	end, source, ok := m.end(day, close)
	if !ok {
		return nil
	}
	out := &rpc.EdgeLevelsOptionPct{MomentValue: m.v0, ClosePct: (cash+sim.units*end)/m.v0*100 - 100, CloseSource: source}
	if close5 != nil && day5 != "" {
		if end5, source5, ok := m.end(day5, *close5); ok {
			out.H5Pct, out.H5Source = new((cash+sim.units*end5)/m.v0*100-100), source5
		}
	}
	return out
}

// levelActual values what the owner did that session in the stock's calls:
// the position after his trades, at the trades' own prices, against the
// modelled value at the moment. A contract he bought that the model does not
// hold needs a recorded price at the valuation day, or the result is absent.
func (m *levelOptModel) levelActual(fills []levelOptFill, day string, close float64, day5 string, close5 *float64) *rpc.EdgeLevelsActual {
	if len(fills) == 0 {
		return nil
	}
	out := &rpc.EdgeLevelsActual{}
	cash := 0.0
	weights, order := map[int64]float64{}, []int64{}
	for _, leg := range m.legs {
		weights[leg.conid] = leg.weight
		order = append(order, leg.conid)
	}
	orders, ended := map[string]bool{}, false
	for _, f := range fills {
		ended = ended || f.lifecycle
		side := "sell"
		if f.qty > 0 {
			side = "buy"
		}
		if key := f.order + "|" + side; !f.lifecycle && !orders[key] {
			orders[key] = true
			if f.qty > 0 {
				out.Buys++
			} else {
				out.Sales++
			}
		}
		cash -= f.weight * f.price
		if _, ok := weights[f.conid]; !ok {
			order = append(order, f.conid)
		}
		weights[f.conid] += f.weight
	}
	value := func(day string, spot float64) (float64, string, bool) {
		v, source := 0.0, rpc.EdgeLevelsRecorded
		for _, conid := range order {
			w := weights[conid]
			if math.Abs(w) < 1e-9 {
				continue
			}
			i := slices.IndexFunc(m.legs, func(l levelOptLeg) bool { return l.conid == conid })
			if i < 0 {
				price, ok := m.book.mark(conid, day)
				if !ok {
					return 0, "", false
				}
				v += w * price
				continue
			}
			price, modelled, ok := m.legValue(m.legs[i], day, spot)
			if !ok {
				return 0, "", false
			}
			if modelled {
				source = rpc.EdgeLevelsModelled
			}
			v += w * price
		}
		return v, source, true
	}
	// The position after his trades is the session statement's, contract by
	// contract; without that statement nothing says so.
	if stated, ok := m.book.stated[day]; ok {
		out.Reconciled = true
		for conid, w := range weights {
			if math.Abs(w-stated[conid]) > 1e-6 {
				out.Reconciled = false
			}
		}
	}
	end, source, ok := value(day, close)
	if !ok || ended {
		// An expiry, exercise or assignment that session is not a trade at
		// a price: the day is counted and not valued.
		return out
	}
	out.Result = &rpc.EdgeLevelsOptionPct{MomentValue: m.v0, ClosePct: (cash+end)/m.v0*100 - 100, CloseSource: source}
	if close5 != nil && day5 != "" {
		if end5, source5, ok := value(day5, *close5); ok {
			out.Result.H5Pct, out.Result.H5Source = new((cash+end5)/m.v0*100-100), source5
		}
	}
	return out
}

// levelLaterBuyBack is the buy back on a later session: after a cut at
// level cut, the first daily close above it within the five sessions after
// the cut's (the cut's own session does not count), bought once at that
// close and judged five sessions after the buy against staying out. A cut
// whose five sessions have not all closed without such a close is pending.
// A leg recorded on the buy's session is priced from the volatility its
// price then implies, so the buy and the end are drawn with one volatility.
func levelLaterBuyBack(cut float64, next []LevelClose, money levelMoney) *rpc.EdgeLevelsEntry {
	legs, book := money.legs, money.book
	e := &rpc.EdgeLevelsEntry{Kind: rpc.EdgeLevelsEntryLaterBuyBack, State: rpc.EdgeLevelsEntryNever}
	for i := range levelHorizon {
		if i >= len(next) {
			e.State = rpc.EdgeLevelsEntryPending
			return e
		}
		if next[i].Close <= cut {
			continue
		}
		e.State, e.Day, e.Price = rpc.EdgeLevelsEntryBought, next[i].Day, next[i].Close
		if j := i + levelHorizon; j < len(next) {
			e.H5Pct = new((next[j].Close/e.Price - 1) * 100)
			at := slices.Clone(legs)
			for k := range at {
				if price, ok := book.mark(at[k].conid, e.Day); ok {
					if at[k].vol, ok = mandate.ImpliedVolatility(true, price, e.Price, at[k].strike, levelYears(e.Day, at[k].expiry)); !ok {
						at[k].vol = 0
					}
				}
			}
			if m, recorded := book.levelOptModelAt(at, e.Day, e.Price, true, money.closes); m != nil && len(legs) > 0 {
				if end, source, ok := m.end(next[j].Day, next[j].Close); ok {
					if !recorded {
						source = rpc.EdgeLevelsModelled
					}
					e.OptionH5Pct, e.OptionSource = new((end/m.v0-1)*100), source
				}
			}
		}
		return e
	}
	return e
}

// levelHorizon is the sessions an entry is judged after, and a later buy
// back may come within.
const levelHorizon = 5

// levelAdds are the adds the two rules under test make after the look, each
// once per session: two consecutive completed five-minute closes above the
// prior session's high; and the reclaim, on a session that opened under the
// prior session's low, two consecutive closes above that low. An add is
// bought at the second close, and only at a close where the index's bar has
// closed at or above the index's own low through the look (a bar the index
// lacks allows none). Each is judged five sessions on against not adding.
func levelAdds(bars []LevelBar, lookIdx int, prior rpc.MarketReadPrior, notUnder func(time.Time) bool, close5 *float64, day5 string, m *levelOptModel) []rpc.EdgeLevelsEntry {
	var out []rpc.EdgeLevelsEntry
	rules := []struct {
		kind  string
		level float64
		on    bool
	}{
		{rpc.EdgeLevelsEntryAddAboveHigh, prior.High, true},
		{rpc.EdgeLevelsEntryAddReclaim, prior.Low, bars[0].Open < prior.Low},
	}
	for _, rule := range rules {
		if !rule.on {
			continue
		}
		above := 0
		for _, b := range bars[lookIdx+1:] {
			if b.Close > rule.level {
				above++
			} else {
				above = 0
			}
			if above < 2 || !notUnder(b.Start) {
				continue
			}
			e := rpc.EdgeLevelsEntry{Kind: rule.kind, State: rpc.EdgeLevelsEntryBought, At: b.Start.Add(5 * time.Minute), Price: b.Close}
			if close5 != nil {
				e.H5Pct = new((*close5/b.Close - 1) * 100)
				if m != nil && day5 != "" {
					if at := m.at(b.Close); at > 0 {
						// The buy's own price is modelled, so the pair is,
						// whatever the end's source.
						if end, _, ok := m.end(day5, *close5); ok {
							e.OptionH5Pct, e.OptionSource = new((end/at-1)*100), rpc.EdgeLevelsModelled
						}
					}
				}
			} else {
				e.State = rpc.EdgeLevelsEntryPending
			}
			out = append(out, e)
			break
		}
	}
	return out
}

// levelOwnerAdds are the calls the owner bought to open on the stock that
// session, one add per order and contract at the order's average price,
// each judged on its own contract: the recorded price five sessions on
// against the price he paid. Without that recorded price the add is pending.
func (b *LevelOptionBook) levelOwnerAdds(fills []levelOptFill, day5 string) []rpc.EdgeLevelsEntry {
	type add struct {
		conid        int64
		at           time.Time
		qty, premium float64
	}
	var keys []string
	adds := map[string]*add{}
	for _, f := range fills {
		if f.qty <= 0 || f.price <= 0 || !f.opening || f.lifecycle {
			continue
		}
		key := f.order + "|" + strconv.FormatInt(f.conid, 10)
		a := adds[key]
		if a == nil {
			a = &add{conid: f.conid, at: f.at}
			adds[key], keys = a, append(keys, key)
		}
		a.qty, a.premium = a.qty+f.qty, a.premium+f.qty*f.price
	}
	var out []rpc.EdgeLevelsEntry
	for _, key := range keys {
		a := adds[key]
		e := rpc.EdgeLevelsEntry{Kind: rpc.EdgeLevelsEntryOwnerAdd, State: rpc.EdgeLevelsEntryPending, At: a.at}
		if price, ok := b.mark(a.conid, day5); ok && day5 != "" {
			e.State, e.OptionH5Pct, e.OptionSource = rpc.EdgeLevelsEntryBought, new((price/(a.premium/a.qty)-1)*100), rpc.EdgeLevelsRecorded
		}
		out = append(out, e)
	}
	return out
}

// LevelReplayEntries counts the buys by kind and half: the later buy backs
// under each reading (after the cuts of the rule in halves) and the adds on
// every day. The days must carry their half.
func LevelReplayEntries(days []rpc.EdgeLevelsDay) []rpc.EdgeLevelsEntrySum {
	var out []rpc.EdgeLevelsEntrySum
	halves := []string{rpc.EdgeLevelsHalfAll, rpc.EdgeLevelsHalfFirst, rpc.EdgeLevelsHalfSecond}
	sum := func(kind, reading, half string, pick func(*rpc.EdgeLevelsDay) []rpc.EdgeLevelsEntry) {
		s := rpc.EdgeLevelsEntrySum{Kind: kind, Reading: reading, Half: half}
		var h5, opt []float64
		for i := range days {
			if half != rpc.EdgeLevelsHalfAll && days[i].Half != half {
				continue
			}
			for _, e := range pick(&days[i]) {
				if e.Kind != kind {
					continue
				}
				if kind == rpc.EdgeLevelsEntryLaterBuyBack {
					s.Cuts++
				}
				switch e.State {
				case rpc.EdgeLevelsEntryBought:
					s.Bought++
				case rpc.EdgeLevelsEntryNever:
					s.Never++
				default:
					s.Pending++
				}
				if e.H5Pct != nil {
					h5 = append(h5, *e.H5Pct)
					if *e.H5Pct > 0 {
						s.H5Wins++
					}
				}
				if e.OptionH5Pct != nil {
					opt = append(opt, *e.OptionH5Pct)
					if *e.OptionH5Pct > 0 {
						s.OptionH5Wins++
					}
					if e.OptionSource == rpc.EdgeLevelsRecorded {
						s.OptionRecorded++
					}
				}
			}
		}
		s.Judged, s.OptionJudged = len(h5), len(opt)
		if len(h5) > 0 {
			s.H5MeanPct = new(levelAvg(h5))
		}
		if len(opt) > 0 {
			s.OptionH5MeanPct = new(levelAvg(opt))
		}
		out = append(out, s)
	}
	for _, half := range halves {
		for _, reading := range []string{rpc.EdgeLevelsReadingPriorLow, rpc.EdgeLevelsReadingDownOnDay} {
			sum(rpc.EdgeLevelsEntryLaterBuyBack, reading, half, func(d *rpc.EdgeLevelsDay) []rpc.EdgeLevelsEntry {
				in := reading == rpc.EdgeLevelsReadingPriorLow && d.Row == rpc.EdgeLevelsRowLosing || reading == rpc.EdgeLevelsReadingDownOnDay && d.DownOnDay
				if !in || d.Look.LaterBuyBack == nil {
					return nil
				}
				return []rpc.EdgeLevelsEntry{*d.Look.LaterBuyBack}
			})
		}
		for _, kind := range []string{rpc.EdgeLevelsEntryAddAboveHigh, rpc.EdgeLevelsEntryAddReclaim, rpc.EdgeLevelsEntryOwnerAdd} {
			sum(kind, "", half, func(d *rpc.EdgeLevelsDay) []rpc.EdgeLevelsEntry { return d.Adds })
		}
	}
	return out
}

// LevelReplayOptionShare counts how much of the days' option figures rests
// on recorded prices, read off each day's held result at the look.
func LevelReplayOptionShare(days []rpc.EdgeLevelsDay) rpc.EdgeLevelsOptionShare {
	var s rpc.EdgeLevelsOptionShare
	for i := range days {
		d := &days[i]
		if d.Actual != nil {
			s.ActualDays++
			switch {
			case d.Actual.Result == nil:
				s.ActualUnpriced++
			case !d.Actual.Reconciled:
				s.ActualUnreconciled++
			}
		}
		held, ok := levelResult(&d.Look, rpc.EdgeLevelsVersionHeld, "")
		if !ok || held.Option == nil {
			s.Unavailable++
			continue
		}
		s.Days++
		if held.Option.CloseSource == rpc.EdgeLevelsRecorded {
			s.CloseRecorded++
		}
		if held.Option.H5Pct != nil {
			s.H5Days++
			if held.Option.H5Source == rpc.EdgeLevelsRecorded {
				s.H5Recorded++
			}
		}
	}
	return s
}
