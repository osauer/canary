// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package bookdelta measures the base-currency dollar delta a held line carries
// and judges whether closing or reducing lines lowers it: the absolute net
// delta of the underlying and of the whole book, with no short option left
// uncovered. The order gate exempts such an exit from the order caps
// (delta_reduction.go in internal/daemon) and the policy check reports what
// the gate would say, so both read one rule. It reads position rows a caller
// already holds and fetches nothing.
package bookdelta

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Leg is one held line the order touches: the quantity the
// measurement saw and the base dollar delta one unit of it carries.
type Leg struct {
	Quantity float64
	UnitBase float64
}

// CoverLeg is one option line of the underlying as the short-leg
// coverage rule sees it.
type CoverLeg struct {
	ConID int
	Right string
	// Expiry is the option's expiry as the positions spell it (YYYYMMDD);
	// a long with none covers nothing.
	Expiry     string
	Quantity   float64
	Multiplier float64
}

// Coverage is the underlying's shares and option lines for the
// short-leg coverage rule.
type Coverage struct {
	// Shares is the underlying's net stock quantity, by ConID, so a sale of
	// one of several stock rows changes the right one.
	Shares  map[int]float64
	Options []CoverLeg
}

// Evidence is one current measurement of the order's
// underlying and of the whole book for the exemption. The zero value is
// "not measured" and never exempts.
type Evidence struct {
	// Current is true only when every held equity and option leg of the
	// book was measured from a current, same-account positions read with no
	// stale row and no missing delta, spot or FX rate.
	Current bool
	// Unread is true when nothing was read because no cap bound the order
	// when the evidence was captured; a cap that binds later (the book's
	// NLV moved before the wire guard) asks for a new preview.
	Unread       bool
	Underlying   string
	BaseCurrency string
	// NetBefore is the signed net dollar delta of the underlying in base
	// currency before the order.
	NetBefore float64
	// BookBefore is the signed net dollar delta of the whole book in base
	// currency before the order, from the same per-row measure.
	BookBefore float64
	// ProtectionLeftOut is the net dollar delta of the hedge-listed long
	// puts BookBefore leaves out; zero when the book holds none or the order
	// sells one, and BookBefore is then the whole book.
	ProtectionLeftOut float64
	// Legs holds the measurement of each contract the order touches, by
	// ConID.
	Legs map[int]Leg
	// Cover is the underlying's shares and option lines for the coverage
	// rule.
	Cover Coverage
	// Reason says, in plain words, why the measurement is not current.
	Reason string
}

// Change is one contract's quantity change: a close or a reduction
// moves Before toward zero.
type Change struct {
	ConID         int
	Contract      rpc.ContractParams
	Action        string
	Before, After float64
}

// ContractDesc names a contract in plain words: "the SYNB stock" or,
// as the Rulebook describes an option leg, "the SYNB 20261218 C 75 option".
func ContractDesc(c rpc.ContractParams) string {
	symbol := strings.ToUpper(strings.TrimSpace(c.Symbol))
	if strings.EqualFold(c.SecType, "OPT") {
		return "the " + OptionDesc(rpc.PositionView{Symbol: symbol, Expiry: c.Expiry, Right: c.Right, Strike: c.Strike}) + " option"
	}
	return "the " + symbol + " stock"
}

// LegBase is the one measurement of a held equity or option row for the
// rule, shared by the trading gate and the policy check: the signed base
// dollar delta the daemon's risk verdicts use (DollarDelta at the
// row's own FX rate), or why the row cannot be measured. A stock row Canary
// marks stale only because it is a zero-value row (flagZeroValueStockPositions,
// "likely inactive or defunct") has a known value of zero and measures as
// zero, so a defunct line cannot make the book unmeasurable. There is no
// other fallback: a row without its rate is unmeasured for both.
func LegBase(row rpc.PositionView, isOption bool, baseCcy string) (float64, string) {
	if !isOption && slices.ContainsFunc(row.WarningDetails, func(w rpc.DataWarning) bool { return w.Code == ZeroValueStockCode }) {
		return 0, ""
	}
	if row.Stale {
		return 0, "has a stale quote"
	}
	dd, ok := DollarDelta(row, isOption)
	if !ok {
		if isOption {
			return 0, "has no delta or no underlying price"
		}
		return 0, "has no price"
	}
	rate, ok := BaseRate(row, baseCcy)
	if !ok {
		return 0, "has no exchange rate to " + wording.Code(baseCcy)
	}
	base := dd * rate
	if math.IsNaN(base) || math.IsInf(base, 0) {
		return 0, "has no usable delta"
	}
	return base, ""
}

// IndexFutureBase measures a held index future, the one future Canary
// trades and models (the hedge of index-hedge.md), as a line of the book: its
// contract value in base currency, the delta the mandate and the reduce plan
// read (left unmeasured, one hedge contract would hold every forced cut to
// the option contract cap). ok is false for any other row; why
// says what is missing when the future cannot be measured. An order on the
// future itself is not judged here: the hedge's sale and its buy-back have
// their own admission.
func IndexFutureBase(row rpc.PositionView, baseCcy string) (base float64, why string, ok bool) {
	if !IsIndexFuture(row) {
		return 0, "", false
	}
	base, why = LegBase(row, false, baseCcy)
	if why != "" {
		why = "the " + FutureSymbol(row) + " future line " + why
	}
	return base, why, true
}

// NetAfter applies the order's quantity changes to the measured net delta.
// It fails, naming the contract, when a changed contract was not measured or
// the measured quantity differs from the one the order was judged against.
func (ev Evidence) NetAfter(changes []Change) (after float64, failed *Change) {
	after = ev.NetBefore
	for i := range changes {
		change := &changes[i]
		leg, ok := ev.Legs[change.ConID]
		if !ok || math.Abs(leg.Quantity-change.Before) > 1e-9 {
			return 0, change
		}
		after += (change.After - change.Before) * leg.UnitBase
	}
	return after, nil
}

// lowersAbsoluteDelta reports whether a net delta moving from before to
// after shrinks in absolute terms, with a tolerance for float noise. A net
// delta of zero cannot be lowered.
func lowersAbsoluteDelta(before, after float64) bool {
	if math.IsNaN(before) || math.IsInf(before, 0) || math.IsNaN(after) || math.IsInf(after, 0) {
		return false
	}
	return math.Abs(after) < math.Abs(before)-1e-9*max(1, math.Abs(before))
}

// Uncovered is the underlying's short option exposure the coverage rule
// finds unprotected, in contracts of each right, after the given changes
// are applied: short calls beyond the long shares and long calls, short
// puts beyond the short shares and long puts (Canary's own pairing of
// opposite-signed legs of one right, internal/strategy). Share-equivalents
// are converted to contracts at the short legs' multiplier.
func (c Coverage) Uncovered(changes []Change) (calls, puts float64) {
	callShares, putShares, callMult, putMult := c.UncoveredShareCounts(changes)
	if callMult > 0 {
		calls = callShares / callMult
	}
	if putMult > 0 {
		puts = putShares / putMult
	}
	return calls, puts
}

// UncoveredShareCounts is Uncovered before the conversion to contracts: the
// unprotected short exposure of each right in shares, and the multiplier
// Uncovered divides it by (the last short leg's of that right, zero when
// there is none). A caller that wants shares reads them here; converting the
// contract count back at any one multiplier is wrong as soon as the short
// legs of a right differ in theirs.
func (c Coverage) UncoveredShareCounts(changes []Change) (callShares, putShares, callMult, putMult float64) {
	shares := 0.0
	for _, q := range c.Shares {
		shares += q
	}
	quantity := func(leg CoverLeg) float64 {
		for _, change := range changes {
			if change.ConID == leg.ConID {
				return change.After
			}
		}
		return leg.Quantity
	}
	for _, change := range changes {
		if _, stock := c.Shares[change.ConID]; stock {
			shares += change.After - change.Before
		}
	}
	var shortCalls, longCalls, shortPuts, longPuts []deltaCoverLine
	for _, leg := range c.Options {
		q := quantity(leg)
		mult := max(leg.Multiplier, 1)
		line := deltaCoverLine{expiry: strings.TrimSpace(leg.Expiry), shares: math.Abs(q) * mult}
		switch {
		case q == 0:
		case strings.HasPrefix(leg.Right, "C") && q < 0:
			shortCalls = append(shortCalls, line)
			callMult = mult
		case strings.HasPrefix(leg.Right, "C"):
			longCalls = append(longCalls, line)
		case strings.HasPrefix(leg.Right, "P") && q < 0:
			shortPuts = append(shortPuts, line)
			putMult = mult
		case strings.HasPrefix(leg.Right, "P"):
			longPuts = append(longPuts, line)
		}
	}
	if callMult > 0 {
		callShares = uncoveredShares(shortCalls, longCalls, max(shares, 0))
	}
	if putMult > 0 {
		putShares = uncoveredShares(shortPuts, longPuts, max(-shares, 0))
	}
	return callShares, putShares, callMult, putMult
}

// deltaCoverLine is one option line of a right, in share-equivalents.
type deltaCoverLine struct {
	expiry string
	shares float64
}

// uncoveredShares is the share-equivalent of the short lines no long line
// or share covers. A long option covers a short option of the same right
// only if it expires on or after the short one's expiry; strike does not matter, a
// near-dated long in a calendar does not count, and a long with no known
// expiry covers nothing. The latest-expiring short takes its cover first,
// since a long that covers it covers every earlier short too; shares cover
// a short of any expiry and are applied last.
func uncoveredShares(shorts, longs []deltaCoverLine, shares float64) float64 {
	slices.SortStableFunc(shorts, func(a, b deltaCoverLine) int { return strings.Compare(b.expiry, a.expiry) })
	slices.SortStableFunc(longs, func(a, b deltaCoverLine) int { return strings.Compare(a.expiry, b.expiry) })
	remaining := 0.0
	for _, short := range shorts {
		need := short.shares
		if short.expiry != "" {
			for i := range longs {
				if longs[i].expiry == "" || longs[i].expiry < short.expiry || longs[i].shares <= 0 {
					continue
				}
				take := min(need, longs[i].shares)
				longs[i].shares -= take
				need -= take
				if need <= 1e-9 {
					break
				}
			}
		}
		remaining += max(need, 0)
	}
	return max(0, remaining-shares)
}

// WithChanges lays an order's changes over the working ones: the order
// trades from where the working orders would leave each line.
func WithChanges(working, order []Change) []Change {
	out := slices.Clone(working)
	for _, change := range order {
		i := slices.IndexFunc(out, func(w Change) bool { return w.ConID == change.ConID })
		if i < 0 {
			out = append(out, change)
			continue
		}
		out[i].After += change.After - change.Before
	}
	return out
}

// removesCover reports whether the order sells long shares or long calls
// (the cover of short calls) or buys back short shares or sells long puts
// (the cover of short puts).
func (c Coverage) removesCover(changes []Change) (calls, puts bool) {
	for _, change := range changes {
		if _, stock := c.Shares[change.ConID]; stock {
			calls = calls || (change.Before > 0 && change.After < change.Before)
			puts = puts || (change.Before < 0 && change.After > change.Before)
			continue
		}
		for _, leg := range c.Options {
			if leg.ConID != change.ConID || change.Before <= 0 || change.After >= change.Before {
				continue
			}
			calls = calls || strings.HasPrefix(leg.Right, "C")
			puts = puts || strings.HasPrefix(leg.Right, "P")
		}
	}
	return calls, puts
}

// Judge applies the rule to a current measurement: the order's changes must
// lower the underlying's absolute delta and the book's, and must not take
// cover away from a short option. It returns the reason a refusal carries.
func (ev Evidence) Judge(name string, changes, working []Change) (bool, string) {
	after, failed := ev.NetAfter(changes)
	if failed != nil {
		return false, fmt.Sprintf("; the %s position has changed since the order was previewed; preview again", strings.TrimPrefix(ContractDesc(failed.Contract), "the "))
	}
	if !lowersAbsoluteDelta(ev.NetBefore, after) {
		return false, fmt.Sprintf("; the exit does not lower the absolute delta of %s (%s before, %s after), so the cap applies",
			name, risk.FormatOrderMoney(math.Abs(ev.NetBefore), ev.BaseCurrency), risk.FormatOrderMoney(math.Abs(after), ev.BaseCurrency))
	}
	bookAfter := ev.BookBefore + (after - ev.NetBefore)
	if !lowersAbsoluteDelta(ev.BookBefore, bookAfter) {
		book := "the whole book"
		if ev.ProtectionLeftOut != 0 {
			book = "the book without its protection puts"
		}
		return false, fmt.Sprintf("; the exit does not lower the absolute delta of %s (%s before, %s after), so the cap applies",
			book, risk.FormatOrderMoney(math.Abs(ev.BookBefore), ev.BaseCurrency), risk.FormatOrderMoney(math.Abs(bookAfter), ev.BaseCurrency))
	}
	// Never leave a short leg uncovered: the order keeps the cap when, after
	// it, a short of a right is uncovered, the uncovered count has not fallen,
	// and the order either made it so or sold cover of that kind (a near-dated
	// long in a calendar is not cover, but selling it on its own still leaves
	// the far short uncovered; closing or reducing the calendar as one combo
	// lowers the count and passes).
	// Other working orders that take cover away count as filled (working).
	callsBefore, putsBefore := ev.Cover.Uncovered(working)
	callsAfter, putsAfter := ev.Cover.Uncovered(WithChanges(working, changes))
	sellsCallCover, sellsPutCover := ev.Cover.removesCover(changes)
	verb := "sale"
	if len(changes) == 1 && strings.EqualFold(strings.TrimSpace(changes[0].Action), rpc.OrderActionBuy) {
		verb = "buy-back"
	}
	if callsAfter > 1e-9 && callsAfter >= callsBefore-1e-9 && (callsAfter > callsBefore+1e-9 || sellsCallCover) {
		return false, fmt.Sprintf("; this %s would leave %s short calls on %s uncovered, so the order cap applies", verb, ContractCount(callsAfter), name)
	}
	if putsAfter > 1e-9 && putsAfter >= putsBefore-1e-9 && (putsAfter > putsBefore+1e-9 || sellsPutCover) {
		return false, fmt.Sprintf("; this %s would leave %s short puts on %s uncovered, so the order cap applies", verb, ContractCount(putsAfter), name)
	}
	return true, ""
}

// ContractCount renders a contract count, whole when it is whole.
func ContractCount(v float64) string {
	return strconv.FormatFloat(math.Ceil(v-1e-9), 'f', -1, 64)
}

// BaseRate is the base-currency value of one unit of the row's currency: 1 for
// the base currency itself, else the row's own FX rate. ok is false when
// either currency or the rate is missing.
func BaseRate(p rpc.PositionView, baseCcy string) (rate float64, ok bool) {
	baseCcy = wording.Code(baseCcy)
	ccy := wording.Code(p.Currency)
	if baseCcy == "" || ccy == "" {
		return 0, false
	}
	if ccy == baseCcy {
		return 1, true
	}
	if p.FXRate != nil && *p.FXRate > 0 {
		return *p.FXRate, true
	}
	return 0, false
}

// ZeroValueStockCode marks a stock row whose quote probe left it with
// zero mark and zero market value: stale as a quote, but a known zero to the
// delta-reducing exit measurement (LegBase).
const ZeroValueStockCode = "zero_value_stock_position"

// OptionMultiplier returns the contract multiplier used to scale a
// per-option Greek into a share-equivalent quantity. PositionView.Multiplier
// comes from the broker's portfolio row and covers standard equity options
// (100), minis (10) and index options (sometimes 50 or 1000). It falls back
// to 100 only when the row carried no positive value. Without the fallback a
// missing multiplier would erase option exposure.
func OptionMultiplier(p rpc.PositionView) int {
	if p.Multiplier > 0 {
		return p.Multiplier
	}
	return 100
}

// DollarDelta is a held row's signed dollar delta in its own currency: shares ×
// mark for a stock, the contract value for a future, and delta × contracts ×
// multiplier × underlying price for an option. ok is false when the price, the
// delta or a future's multiplier is missing.
func DollarDelta(row rpc.PositionView, isOption bool) (delta float64, ok bool) {
	if isOption {
		if row.Delta == nil {
			return 0, false
		}
		spot := 0.0
		if row.Underlying != nil && *row.Underlying > 0 {
			spot = *row.Underlying
		} else if row.PrevClose != nil && *row.PrevClose > 0 {
			spot = *row.PrevClose
		}
		if spot <= 0 {
			return 0, false
		}
		return *row.Delta * row.Quantity * float64(OptionMultiplier(row)) * spot, true
	}
	if row.Mark <= 0 {
		return 0, false
	}
	if isFuture(row) {
		// A future's dollar delta is its contract value: quantity × price ×
		// multiplier (the index hedge).
		if row.Multiplier <= 0 {
			return 0, false
		}
		return row.Quantity * row.Mark * float64(row.Multiplier), true
	}
	return row.Quantity * row.Mark, true
}

// isFuture reports a held futures row, as the positions spell it.
func isFuture(row rpc.PositionView) bool {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case rpc.SecTypeFuture, "FUT":
		return true
	}
	return false
}

// IsIndexFuture reports a held Micro E-mini S&P 500 future: the
// hedge's contract root in USD. Any other future stays unmodelled.
func IsIndexFuture(row rpc.PositionView) bool {
	return isFuture(row) && wording.Code(row.Symbol) == IndexFutureSymbol && wording.Code(row.Currency) == "USD"
}

// FutureSymbol names a future's line as the owner knows it: its
// local symbol (MESZ6), else root and month.
func FutureSymbol(row rpc.PositionView) string {
	if sym := strings.ToUpper(strings.TrimSpace(row.LocalSymbol)); sym != "" {
		return sym
	}
	return strings.TrimSpace(wording.Code(row.Symbol) + " " + row.Expiry)
}

// IndexFutureSymbol is the hedge's contract root on CME.
const IndexFutureSymbol = "MES"

// OptionDesc names an option line by symbol, expiry, right and strike:
// "SYNB 20261218 C 75".
func OptionDesc(o rpc.PositionView) string {
	return fmt.Sprintf("%s %s %s %s", o.Symbol, o.Expiry, o.Right, TrimFloat(o.Strike))
}

// TrimFloat renders two decimals without trailing zeros.
func TrimFloat(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
}

// IsStockType reports whether a security type names a share: a stock or an
// ETF.
func IsStockType(secType string) bool {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF":
		return true
	default:
		return false
	}
}
