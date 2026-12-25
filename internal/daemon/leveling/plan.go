// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The commission bound of a conversion (assumption A1 of the design note):
// IBKR charges 0.2 bp of value on IDEALPRO, at least USD 2.
const (
	commissionBP     = 0.2
	commissionMinUSD = 2.0
	// maxPayers bounds the payers one loan's combinations
	// are drawn from: the five cheapest allowed.
	maxPayers = 5
)

// Input is everything the pure planner reads.
type Input struct {
	BaseCurrency string
	// Ledger is the account ledger per currency (cashplan.LedgerAt); only
	// TradeDate, Observed and ExchangeRate are read. LedgerReason is set
	// when the ledger is unavailable, or older than a confirmed fill.
	Ledger       map[string]cashplan.LedgerRow
	LedgerReason string
	// Working names every currency a working CASH order at the broker buys
	// or sells; WorkingReason is set when the complete open-order list
	// cannot be read.
	Working       map[string]bool
	WorkingReason string
	// Committed is the cash working buy orders and armed queued buys hold
	// per currency; CommittedUnknown names a currency whose commitments have
	// no price bound (key "" applies to every currency).
	Committed        map[string]float64
	CommittedUnknown map[string]string
	// OrderCapBase is the order cap in force of [order_limits] in base
	// currency; OrderCapReason says why it is unavailable.
	OrderCapBase   float64
	OrderCapReason string
	// Rates are each currency's interest rates measured from the broker's
	// statements; RatesThrough is the latest statement day read and
	// RatesReason says why none are available.
	Rates        map[string]cashinterest.MeasuredRate
	RatesThrough string
	RatesReason  string
	// Unpaired names the IDEALPRO pairs (EUR.USD) that did not resolve to a
	// contract this generation, with the reason; a payer that needs one does
	// not repay that loan.
	Unpaired map[string]string
	// Previous is each conversion's quantity in the previous generation, by
	// Identity.
	Previous map[string]int
}

// Leg is one planned conversion.
type Leg struct {
	Block    *rpc.TradeProposalCurrencyLeveling
	Contract rpc.ContractParams
	Action   string
	Quantity int
}

// Bundle is one loan's conversions, cheapest payer first.
type Bundle struct {
	Currency string
	Legs     []Leg
}

type Plan struct {
	Status  rpc.TradeProposalCurrencyLevelingStatus
	Bundles []Bundle
}

// planner carries one generation's arithmetic.
type planner struct {
	bucket                 *policyfiles.CurrencyLeveling
	in                     Input
	base                   string
	st                     *rpc.TradeProposalCurrencyLevelingStatus
	idx                    map[string]int
	cash, rate             map[string]float64
	trigger, cushion, slip float64
	payback                int
	usdRate                float64
}

// PlanFor plans every ledger currency. It generates no
// proposals; rows carry the pair, not yet its contract id.
func PlanFor(bucket *policyfiles.CurrencyLeveling, in Input) Plan {
	base := normCcy(in.BaseCurrency)
	plan := Plan{Status: rpc.TradeProposalCurrencyLevelingStatus{
		BaseCurrency: base, BalanceSource: rpc.CurrencyLevelingBalanceTradeDate, NeedsYourNumber: bucket.MissingNumbers(),
		Reason: in.LedgerReason, RatesSource: rpc.CurrencyLevelingRatesBrokerStatements, RatesThrough: in.RatesThrough, RatesReason: in.RatesReason,
		Currencies: []rpc.TradeProposalCurrencyLevelingCurrency{},
	}}
	if bucket != nil {
		st := &plan.Status
		st.TriggerBase, st.CushionBase, st.MaxSlippageBP = cloneFloat64Ptr(bucket.TriggerBase), cloneFloat64Ptr(bucket.CushionBase), cloneFloat64Ptr(bucket.MaxSlippageBP)
		if bucket.PaybackDays != nil {
			st.PaybackDays = new(*bucket.PaybackDays)
		}
	}
	if in.OrderCapReason == "" && positiveFinite(in.OrderCapBase) {
		plan.Status.OrderCapBase = new(in.OrderCapBase)
	}
	p := &planner{bucket: bucket, in: in, base: base, st: &plan.Status, idx: map[string]int{}, cash: map[string]float64{}, rate: map[string]float64{}}
	plan.Bundles = p.run()
	return plan
}

// cashOf reads ccy's trade-date cash and ledger rate; the
// reason says why either is unavailable.
func cashOf(in Input, ccy string) (cash, rate float64, reason string) {
	row, ok := in.Ledger[ccy]
	switch {
	case !ok:
		return 0, 0, fmt.Sprintf("the account ledger has no %s row; its cash is unavailable, not zero", ccy)
	case !row.Observed || !finite(row.TradeDate):
		return 0, 0, fmt.Sprintf("the account ledger's %s row carries no cash balance; unavailable, not zero", ccy)
	case !positiveFinite(row.ExchangeRate):
		return 0, 0, fmt.Sprintf("the account ledger carries no exchange rate for %s, so its cash cannot be compared with the trigger", ccy)
	}
	return row.TradeDate, row.ExchangeRate, ""
}

func (p *planner) cur(ccy string) *rpc.TradeProposalCurrencyLevelingCurrency {
	return &p.st.Currencies[p.idx[ccy]]
}

func (p *planner) set(ccy, state, reason string) {
	c := p.cur(ccy)
	c.State, c.Reason = state, reason
}

// borrowed describes a loan for its reason line.
func (p *planner) borrowed(ccy string) string {
	cash, rate := p.cash[ccy], p.rate[ccy]
	return fmt.Sprintf("%s is borrowed: %s (%s), beyond the %s band", ccy, Money(cash, ccy, true), Money(cash*rate, p.base, true), Money(p.trigger, p.base, false))
}

func (p *planner) run() []Bundle {
	for _, ccy := range slices.Sorted(maps.Keys(p.in.Ledger)) {
		c := rpc.TradeProposalCurrencyLevelingCurrency{Currency: ccy, DeliberateCarry: p.bucket.CarriesDeliberately(ccy)}
		if cash, rate, reason := cashOf(p.in, ccy); reason != "" {
			c.State, c.Reason = rpc.CurrencyLevelingStateCashUnavailable, reason
		} else {
			c.Cash, c.CashBase, c.ExchangeRate = new(cash), new(cash*rate), new(rate)
			p.cash[ccy], p.rate[ccy] = cash, rate
		}
		p.idx[ccy] = len(p.st.Currencies)
		p.st.Currencies = append(p.st.Currencies, c)
	}
	available := slices.Sorted(maps.Keys(p.cash))
	if missing := p.bucket.MissingNumbers(); len(missing) > 0 {
		for _, ccy := range available {
			p.set(ccy, rpc.CurrencyLevelingStateHold, "needs your number: "+strings.Join(missing, ", "))
		}
		return nil
	}
	p.trigger, p.cushion, p.slip, p.payback = *p.bucket.TriggerBase, *p.bucket.CushionBase, *p.bucket.MaxSlippageBP/10000, *p.bucket.PaybackDays
	var loans, candidates []string
	for _, ccy := range available {
		cash, rate := p.cash[ccy], p.rate[ccy]
		switch {
		case p.cur(ccy).DeliberateCarry:
			p.set(ccy, rpc.CurrencyLevelingStateDeliberateCarry, fmt.Sprintf("deliberate_carry = true: %s stays at %s on purpose; it is never repaid and never pays", ccy, Money(cash, ccy, true)))
		case cash*rate < -p.trigger:
			p.cur(ccy).Role = rpc.CurrencyLevelingRoleLoan
			loans = append(loans, ccy)
		case cash < 0:
			p.set(ccy, rpc.CurrencyLevelingStateInBand, fmt.Sprintf("%s is borrowed, %s (%s), but within the %s band, so it is not repaid",
				ccy, Money(cash, ccy, true), Money(cash*rate, p.base, true), Money(p.trigger, p.base, false)))
		default:
			p.set(ccy, rpc.CurrencyLevelingStateInBand, fmt.Sprintf("%s is not borrowed (%s)", ccy, Money(cash, ccy, true)))
			candidates = append(candidates, ccy)
		}
	}
	if len(loans) == 0 {
		return nil
	}
	if why := p.bucketHold(); why != "" {
		for _, ccy := range loans {
			p.set(ccy, rpc.CurrencyLevelingStateHold, p.borrowed(ccy)+"; "+why)
		}
		return nil
	}
	rates := map[string]float64{}
	var ready []string
	for _, ccy := range loans {
		rate, through, bound, ok := p.in.Rates[ccy].LoanRate()
		c := p.cur(ccy)
		switch {
		case !ok:
			p.set(ccy, rpc.CurrencyLevelingStateHold, p.borrowed(ccy)+fmt.Sprintf("; what the %s loan costs is not in the broker's statements yet, so no repayment can be weighed; it is once the first statement shows its interest", ccy))
			continue
		case p.in.Working[ccy]:
			p.set(ccy, rpc.CurrencyLevelingStateHold, p.borrowed(ccy)+"; a conversion in "+ccy+" is already working at the broker, so nothing more is proposed until it fills or is cancelled")
		}
		c.LoanRate, c.LoanRateThrough, c.LoanRateBound = new(rate), through, bound
		if !p.in.Working[ccy] {
			rates[ccy] = rate
			ready = append(ready, ccy)
		}
	}
	spendable := p.payers(candidates)
	// Dearest loan first: each unit of cash saves most where the loan rate is
	// highest. At equal rates the larger loan, then the name.
	slices.SortFunc(ready, func(a, b string) int {
		switch {
		case rates[a] != rates[b]:
			return cmpFloatDesc(rates[a], rates[b])
		case p.cash[a]*p.rate[a] != p.cash[b]*p.rate[b]:
			return cmpFloatDesc(-p.cash[a]*p.rate[a], -p.cash[b]*p.rate[b])
		}
		return strings.Compare(a, b)
	})
	pays := map[string][]string{}
	var bundles []Bundle
	for _, loan := range ready {
		bundle, why := p.planLoan(loan, rates[loan], spendable)
		if bundle == nil {
			p.set(loan, rpc.CurrencyLevelingStateHold, p.borrowed(loan)+"; "+why)
			continue
		}
		n := len(bundle.Legs)
		conversions := "a conversion follows"
		if n > 1 {
			conversions = fmt.Sprintf("%d conversions follow, approved together", n)
		}
		p.set(loan, rpc.CurrencyLevelingStateConvert, p.borrowed(loan)+fmt.Sprintf(", costing %s a year; %s", Percent(rates[loan]), conversions))
		for _, leg := range bundle.Legs {
			b := leg.Block
			p.cur(b.FundingCurrency).PaysBase += b.Spent * p.rate[b.FundingCurrency]
			pays[b.FundingCurrency] = append(pays[b.FundingCurrency], loan)
		}
		bundles = append(bundles, *bundle)
	}
	for _, ccy := range slices.Sorted(maps.Keys(pays)) {
		c := p.cur(ccy)
		c.State = rpc.CurrencyLevelingStatePays
		c.Reason = fmt.Sprintf("%s pays about %s of the %s %s, earning %s a year", ccy, Money(c.PaysBase, p.base, false), strings.Join(pays[ccy], " and "), briefview.PluralNoun(len(pays[ccy]), "loan"), Percent(*c.CashRate))
	}
	for _, ccy := range slices.Sorted(maps.Keys(spendable)) {
		if c := p.cur(ccy); c.State != rpc.CurrencyLevelingStatePays && c.CashRate != nil {
			c.Reason = fmt.Sprintf("%s is not borrowed (%s) and earns %s a year; it does not pay: %s", ccy, Money(p.cash[ccy], ccy, true), Percent(*c.CashRate), p.notPaying(ccy, rates, ready))
		}
	}
	return bundles
}

// bucketHold is why no loan can be planned at all.
func (p *planner) bucketHold() string {
	in := p.in
	switch {
	case in.LedgerReason != "":
		return in.LedgerReason
	case in.WorkingReason != "":
		return in.WorkingReason
	case in.OrderCapReason != "" || !positiveFinite(in.OrderCapBase):
		return "the order cap in force is unavailable (" + nonEmptyString(in.OrderCapReason, "no cap") + "), so no repayment can be sized"
	case in.RatesReason != "":
		return in.RatesReason
	case p.base == "":
		return "the account's base currency is unknown"
	}
	if p.base == "USD" {
		p.usdRate = 1
	} else if row, ok := in.Ledger["USD"]; ok && positiveFinite(row.ExchangeRate) {
		p.usdRate = row.ExchangeRate
	} else {
		return "the ledger carries no USD rate, so a conversion's minimum commission (USD 2) cannot be valued"
	}
	return ""
}

// payers measures what each candidate may spend, in base currency: its
// trade-date cash less what working and armed buys hold, less the cushion it
// keeps. A currency in motion, with unbounded commitments or no measured cash
// rate does not pay; its status says why.
func (p *planner) payers(candidates []string) map[string]float64 {
	out := map[string]float64{}
	for _, ccy := range candidates {
		c := p.cur(ccy)
		note := func(why string) {
			c.Reason = fmt.Sprintf("%s is not borrowed (%s); it does not pay: %s", ccy, Money(p.cash[ccy], ccy, true), why)
		}
		switch {
		case p.in.Working[ccy]:
			note("a conversion in " + ccy + " is already working at the broker, so its cash is in motion")
			continue
		case p.in.CommittedUnknown[ccy] != "":
			note(p.in.CommittedUnknown[ccy])
			continue
		case p.in.CommittedUnknown[""] != "":
			note(p.in.CommittedUnknown[""])
			continue
		}
		rate, through, bound, ok := p.in.Rates[ccy].CashRate()
		if !ok {
			note("what its cash earns is not in the broker's statements yet")
			continue
		}
		c.CashRate, c.CashRateThrough, c.CashRateBound = new(rate), through, bound
		spend := (p.cash[ccy]-p.in.Committed[ccy])*p.rate[ccy] - p.cushion
		c.SpendableBase = new(max(spend, 0))
		if spend <= 0 {
			note(fmt.Sprintf("after working and armed buys it holds no more than the %s cushion it keeps", Money(p.cushion, p.base, false)))
			continue
		}
		c.Role = rpc.CurrencyLevelingRolePayer
		out[ccy] = spend
	}
	return out
}

// notPaying says why a payer with cash took no part.
func (p *planner) notPaying(ccy string, rates map[string]float64, loans []string) string {
	cashRate := *p.cur(ccy).CashRate
	dearer := false
	for _, loan := range loans {
		if cashRate < rates[loan] {
			dearer = true
		}
	}
	if !dearer {
		return "its cash earns at least what any loan costs, and leveling never sells a currency that earns more than the loan costs"
	}
	return "cheaper currencies cover the loans, or a conversion from it would not pay back within the payback window"
}

// candidate is one combination of payers for a loan.
type candidate struct {
	payers []string
	values []float64
	full   bool
	score  float64
}

// cost is a conversion's worst-case cost in base currency: the commission
// bound and the slippage bound.
func (p *planner) cost(v float64) float64 {
	return max(commissionBP/10000*v, commissionMinUSD*p.usdRate) + p.slip*v
}

// saving is the interest a conversion of v saves within the payback window.
func (p *planner) saving(v, spread float64) float64 {
	return v * spread * float64(p.payback) / 365
}

// breakeven is the smallest conversion that pays back at spread; false when
// none does.
func (p *planner) breakeven(spread float64) (float64, bool) {
	per := spread*float64(p.payback)/365 - p.slip - commissionBP/10000
	if per <= 0 {
		return 0, false
	}
	return commissionMinUSD * p.usdRate / (spread*float64(p.payback)/365 - p.slip), true
}

// need is the loan's planned repayment in base currency, the middle of the
// band from zero to the cushion, held to the order cap; capped reports the
// cap held it.
func (p *planner) need(loan string) (need float64, capped bool) {
	debt := -p.cash[loan] * p.rate[loan]
	need = debt + p.cushion/2
	if limit := p.in.OrderCapBase - p.cushion/2; need > limit {
		return max(limit, 0), true
	}
	return need, false
}

// planLoan picks the loan's conversions from what the payers have left and
// deducts their allotments; nil and the reason when none qualifies.
func (p *planner) planLoan(loan string, loanRate float64, spendable map[string]float64) (*Bundle, string) {
	var allowed, dearer, unpaired []string
	for _, ccy := range slices.Sorted(maps.Keys(spendable)) {
		if spendable[ccy] <= 0 {
			continue
		}
		pair, _, err := fxrates.MajorPair(loan, ccy)
		name := pair.Symbol + "." + pair.Currency
		switch {
		case err != nil:
			unpaired = append(unpaired, fmt.Sprintf("%s has no pair Canary can trade on IDEALPRO", ccy))
		case p.in.Unpaired[name] != "":
			unpaired = append(unpaired, fmt.Sprintf("the %s contract cannot be resolved (%s)", name, p.in.Unpaired[name]))
		case *p.cur(ccy).CashRate >= loanRate:
			dearer = append(dearer, fmt.Sprintf("%s earns %s", ccy, Percent(*p.cur(ccy).CashRate)))
		default:
			allowed = append(allowed, ccy)
		}
	}
	if len(allowed) == 0 {
		switch {
		case len(dearer) > 0:
			return nil, fmt.Sprintf("the loan costs %s a year and every currency with cash to spare earns at least that (%s); leveling never sells a currency that earns more than the loan costs", Percent(loanRate), strings.Join(dearer, ", "))
		case len(unpaired) > 0:
			return nil, "no conversion can be named: " + strings.Join(unpaired, "; ")
		}
		return nil, fmt.Sprintf("no other currency holds cash above the %s cushion to repay it, and leveling never borrows one currency to repay another", Money(p.cushion, p.base, false))
	}
	// Cheapest cash first: at equal rates the base currency, then the larger.
	slices.SortStableFunc(allowed, func(a, b string) int {
		ra, rb := *p.cur(a).CashRate, *p.cur(b).CashRate
		switch {
		case ra != rb:
			return cmpFloatDesc(rb, ra)
		case (a == p.base) != (b == p.base):
			if a == p.base {
				return -1
			}
			return 1
		}
		return cmpFloatDesc(spendable[a], spendable[b])
	})
	allowed = allowed[:min(len(allowed), maxPayers)]
	need, capped := p.need(loan)
	var best *candidate
	for mask := 1; mask < 1<<len(allowed); mask++ {
		var subset []string
		for i, ccy := range allowed {
			if mask&(1<<i) != 0 {
				subset = append(subset, ccy)
			}
		}
		c, ok := p.candidate(loanRate, need, subset, spendable)
		if !ok {
			continue
		}
		if best == nil || c.full && !best.full || c.full == best.full && (c.score > best.score+1e-9 || math.Abs(c.score-best.score) <= 1e-9 && len(c.payers) < len(best.payers)) {
			best = &c
		}
	}
	if best == nil {
		cheapest := allowed[0]
		spread := loanRate - *p.cur(cheapest).CashRate
		return nil, fmt.Sprintf("no conversion pays for itself within %d days: the cheapest currency allowed to pay, %s, earns %s against the loan's %s, which saves about %s on %s against a cost of up to %s",
			p.payback, cheapest, Percent(*p.cur(cheapest).CashRate), Percent(loanRate),
			Money(p.saving(min(need, spendable[cheapest]), spread), p.base, false), Money(min(need, spendable[cheapest]), p.base, false), Money(p.cost(min(need, spendable[cheapest])), p.base, false))
	}
	return p.legs(loan, loanRate, need, capped, *best, spendable), ""
}

// candidate fills subset, cheapest first: each payer gives all it can and
// the last gives the rest; the last conversion is never smaller than what
// pays back, the one before it giving up the difference. Every conversion
// must pay back on its own.
func (p *planner) candidate(loanRate, need float64, subset []string, spendable map[string]float64) (candidate, bool) {
	c := candidate{payers: subset, values: make([]float64, len(subset))}
	rest := need
	for i, ccy := range subset {
		take := min(spendable[ccy], rest)
		if take <= cashplan.MoneyEpsilon {
			return c, false
		}
		c.values[i], rest = take, rest-take
	}
	c.full = rest <= cashplan.MoneyEpsilon
	if last := len(subset) - 1; last > 0 {
		if m, ok := p.breakeven(loanRate - *p.cur(subset[last]).CashRate); ok && c.values[last] < m {
			shift := min(m-c.values[last], c.values[last-1], spendable[subset[last]]-c.values[last])
			c.values[last-1] -= shift
			c.values[last] += shift
		}
	}
	for i, ccy := range subset {
		v, spread := c.values[i], loanRate-*p.cur(ccy).CashRate
		gain := p.saving(v, spread) - p.cost(v)
		if gain <= 0 {
			return c, false
		}
		c.score += gain
	}
	return c, true
}

// legs sizes the chosen combination's conversions and deducts each one's
// allotment from its payer. Each conversion gets its share of the target: its
// planned value plus a share of half the cushion as its ceiling, minus the
// same as its floor, so the bundle lands between zero and the cushion and
// never above, whatever order its conversions fill in.
func (p *planner) legs(loan string, loanRate, need float64, capped bool, c candidate, spendable map[string]float64) *Bundle {
	total := 0.0
	for _, v := range c.values {
		total += v
	}
	cash, rate := p.cash[loan], p.rate[loan]
	bundle := &Bundle{Currency: loan}
	for i, payer := range c.payers {
		v := c.values[i]
		share := p.cushion / 2 * v / total
		ceiling, floor := (v+share)/rate, max(v-share, 0)/rate
		allot := min(spendable[payer], (v+share)*(1+p.slip))
		spendable[payer] -= allot
		payerRate := p.rate[payer]
		allotUnits := allot / payerRate
		pair, inverted, _ := fxrates.MajorPair(loan, payer)
		pair.PrimaryExch, pair.LocalSymbol = "", pair.Symbol+"."+pair.Currency
		symbolRate, pairRate := rate, payerRate
		if inverted {
			symbolRate, pairRate = payerRate, rate
		}
		price := symbolRate / pairRate
		far, near := price*(1+p.slip), price*(1-p.slip)
		leg := Leg{Contract: pair}
		var lo, hiBand, hiFunding int
		if pair.Currency == loan {
			// SELL the payer symbol for the borrowed pair currency: the
			// quantity counts what is spent; q × fill comes in.
			leg.Action = rpc.OrderActionSell
			lo = int(math.Ceil(floor/near - 1e-9))
			hiBand = int(math.Floor(ceiling/far + 1e-9))
			hiFunding = int(math.Floor(allotUnits + 1e-9))
		} else {
			// BUY the borrowed symbol with the payer currency: the quantity
			// counts what comes in; at most q × the bound's far edge is spent.
			leg.Action = rpc.OrderActionBuy
			lo = int(math.Ceil(floor - 1e-9))
			hiBand = int(math.Floor(ceiling + 1e-9))
			hiFunding = int(math.Floor(allotUnits/far + 1e-9))
		}
		hi := min(hiBand, hiFunding)
		qty := max(hi, 0)
		if hi >= lo {
			qty = lo + (hi-lo)/2
			if prev, ok := p.in.Previous[Identity(loan, pair.LocalSymbol, leg.Action)]; ok && prev >= lo && prev <= hi {
				qty = prev
			}
		}
		payerCash, committed := p.cash[payer], p.in.Committed[payer]
		cashRate := p.cur(payer).CashRate
		loanStatus := p.cur(loan)
		b := &rpc.TradeProposalCurrencyLeveling{
			Leg: i + 1, Legs: len(c.payers),
			Currency: loan, FundingCurrency: payer, Pair: pair.LocalSymbol, PairSymbol: pair.Symbol, PairCurrency: pair.Currency,
			BalanceSource: rpc.CurrencyLevelingBalanceTradeDate, Cash: cash, Target: cash + ceiling, FundingCash: payerCash, FundingCommitted: committed,
			Allotment: allotUnits, ExchangeRate: rate, PlanningPrice: price,
			TriggerBase: p.trigger, CushionBase: p.cushion, MaxSlippageBP: p.slip * 10000, OrderCapBase: p.in.OrderCapBase,
			LoanRate: loanRate, LoanRateThrough: loanStatus.LoanRateThrough, LoanRateBound: loanStatus.LoanRateBound,
			FundingRate: *cashRate, FundingRateThrough: p.cur(payer).CashRateThrough, FundingRateBound: p.cur(payer).CashRateBound,
			PaybackDays: p.payback, HeldToCap: capped, FundingShort: !c.full,
		}
		if leg.Action == rpc.OrderActionSell {
			b.Received, b.Spent = float64(qty)*price, float64(qty)
		} else {
			b.Received, b.Spent = float64(qty), float64(qty)*price
		}
		b.FundingAfter = payerCash - committed - b.Spent
		b.ValueBase = b.Received * rate
		// Published in cents, saving down and cost up: a full-precision float can
		// differ in its last bit between machines, and the rows feed signed terms.
		b.SavingBase, b.CostBase = CentsDown(p.saving(b.ValueBase, loanRate-*cashRate)), CentsUp(p.cost(b.ValueBase))
		leg.Block, leg.Quantity = b, qty
		bundle.Legs = append(bundle.Legs, leg)
	}
	return bundle
}

// WorkingFrom names both currencies of every working CASH
// order in scope, whoever placed it.
func WorkingFrom(orders []ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope) map[string]bool {
	out := map[string]bool{}
	for _, o := range orders {
		if !orderbook.BrokerOrderWorking(o) || !strings.EqualFold(strings.TrimSpace(o.SecType), "CASH") {
			continue
		}
		if account := strings.TrimSpace(o.Account); account != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		for _, ccy := range []string{normCcy(o.Symbol), normCcy(o.Currency)} {
			if ccy != "" {
				out[ccy] = true
			}
		}
		if sym, quote, ok := strings.Cut(normCcy(o.LocalSymbol), "."); ok {
			out[sym], out[quote] = true, true
		}
	}
	return out
}

// Identity names a conversion across generations: the
// borrowed currency, the pair and the side.
func Identity(ccy, pair, action string) string {
	return ccy + "|" + pair + "|" + action
}
