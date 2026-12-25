// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Broker cash interest rates (rpc.CashInterestRates): credit and debit rates
// are the broker's live rates; an entered number is a bug. They are read from
// the "Interest Details (Tiers)" rows of the retained Flex statements, the
// latest generation of each row winning. The account read annotates every
// currency row with them, so the cash sweep's economics, the policy check and
// Desk read the broker's rate from one place.

const sideCredit = "credit"

const sideDebit = "debit"

// InterestTierRow is one parsed tier with its side and the broker's
// generation time of the statement it came from.
type InterestTierRow struct {
	flexstmt.InterestTier
	Side        string
	GeneratedAt time.Time
}

// InterestTiersFrom collects every tier row of every statement that
// carries the section, the latest generation winning per currency, type,
// value date and tier, sorted for stable output. sectionSeen is false while
// no statement carries the section at all.
func InterestTiersFrom(statements []flexstmt.Statement) (rows []InterestTierRow, sectionSeen bool) {
	latest := map[string]InterestTierRow{}
	for _, st := range statements {
		t := st.InterestTiers
		if t == nil || !t.Present {
			continue
		}
		sectionSeen = true
		for _, tier := range t.Rows {
			side := tierSide(tier)
			if side == "" {
				continue
			}
			key := strings.Join([]string{tier.Currency, tier.Type, tier.ValueDate.Format(time.DateOnly), tier.Tier}, "|")
			if old, ok := latest[key]; ok && !st.WhenGenerated.After(old.GeneratedAt) {
				continue
			}
			latest[key] = InterestTierRow{InterestTier: tier, Side: side, GeneratedAt: st.WhenGenerated}
		}
	}
	for _, row := range latest {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b InterestTierRow) int {
		return cmp.Or(cmp.Compare(a.Currency, b.Currency), cmp.Compare(a.Side, b.Side), a.ValueDate.Compare(b.ValueDate), tierOrder(a.InterestTier, b.InterestTier))
	})
	return rows, sectionSeen
}

// tierSide tells a credit tier from a debit tier by the
// broker's signs: a negative principal or interest is a loan. A row that
// carries neither sign is classified by its interest type; interest on
// short-sale proceeds is not cash-balance interest and is left out.
func tierSide(tier flexstmt.InterestTier) string {
	typ := strings.ToLower(tier.Type)
	if strings.Contains(typ, "short") {
		return ""
	}
	for _, v := range []*float64{tier.Principal, tier.Interest} {
		switch {
		case v == nil || *v == 0:
			continue
		case *v < 0:
			return sideDebit
		default:
			return sideCredit
		}
	}
	switch {
	case strings.Contains(typ, "debit"):
		return sideDebit
	case strings.Contains(typ, "credit"):
		return sideCredit
	}
	return ""
}

// tierOrder sorts tiers by threshold, then by tier number.
func tierOrder(a, b flexstmt.InterestTier) int {
	ta, tb := math.Inf(1), math.Inf(1)
	if a.Threshold != nil {
		ta = math.Abs(*a.Threshold)
	}
	if b.Threshold != nil {
		tb = math.Abs(*b.Threshold)
	}
	if c := cmp.Compare(ta, tb); c != 0 {
		return c
	}
	na, ea := strconv.Atoi(a.Tier)
	nb, eb := strconv.Atoi(b.Tier)
	if ea == nil && eb == nil {
		return cmp.Compare(na, nb)
	}
	return cmp.Compare(a.Tier, b.Tier)
}

// InterestRatesFor is one currency's rates from the cached tiers: the
// credit side for cash (a negative balance holds no cash) and the debit side
// for the amount borrowed. cash is the ledger's current balance, nil when
// not observed.
func InterestRatesFor(rows []InterestTierRow, sectionSeen bool, reason, ccy string, cash *float64, readAt, now time.Time) rpc.CashInterestRates {
	var credit, debit *float64
	if cash != nil && finite(*cash) {
		credit, debit = new(max(*cash, 0)), new(max(-*cash, 0))
	}
	return rpc.CashInterestRates{Source: rpc.CashInterestSourceFlexTiers, ReadAt: readAt,
		Credit: interestSideFor(rows, sectionSeen, reason, ccy, sideCredit, credit, now),
		Debit:  interestSideFor(rows, sectionSeen, reason, ccy, sideDebit, debit, now)}
}

func interestSideFor(rows []InterestTierRow, sectionSeen bool, reason, ccy, side string, balance *float64, now time.Time) rpc.CashInterestSide {
	out := rpc.CashInterestSide{State: rpc.CashInterestStateUnavailable}
	if reason != "" {
		out.Reason = reason
		return out
	}
	if !sectionSeen {
		out.Reason = "no retained statement carries the Interest Details (Tiers) section yet"
		return out
	}
	var mine []InterestTierRow
	var latest time.Time
	for _, row := range rows {
		if row.Currency == ccy && row.Side == side {
			mine = append(mine, row)
			if row.ValueDate.After(latest) {
				latest = row.ValueDate
			}
		}
	}
	if len(mine) == 0 {
		if side == sideDebit {
			out.Reason = fmt.Sprintf("no %s debit row in the broker's statements: the account has not borrowed %s on a statement day", ccy, ccy)
		} else {
			out.Reason = fmt.Sprintf("no %s credit row in the broker's statements: the account held no %s cash on a statement day", ccy, ccy)
		}
		return out
	}
	out.LastValueDate = latest.Format(time.DateOnly)
	if age := reconcile.BusinessDaysApart(latest, now); age > rpc.CashInterestMaxValueDateBusinessDays {
		out.Reason = fmt.Sprintf("the latest %s %s row is dated %s, %d business days ago, so the live rate is unknown", ccy, side, out.LastValueDate, age)
		return out
	}
	var tiers []rpc.CashInterestTier
	var generated time.Time
	principal := 0.0
	for _, row := range mine {
		if !row.ValueDate.Equal(latest) {
			continue
		}
		tiers = append(tiers, rpc.CashInterestTier{Tier: row.Tier, Threshold: cloneFloat64Ptr(row.Threshold), Rate: *row.RatePct / 100,
			Principal: cloneFloat64Ptr(row.Principal), Interest: cloneFloat64Ptr(row.Interest)})
		if row.Principal != nil {
			principal += math.Abs(*row.Principal)
		}
		if row.GeneratedAt.After(generated) {
			generated = row.GeneratedAt
		}
	}
	source := rpc.CashInterestBalanceLedger
	if balance == nil {
		balance, source = new(principal), rpc.CashInterestBalanceStatement
	}
	pick := pickTier(tiers, *balance)
	out.State, out.Reason, out.LastValueDate = rpc.CashInterestStateAvailable, "", ""
	out.Rate, out.Tier, out.Balance, out.BalanceSource = new(pick.Rate), pick.Tier, balance, source
	out.ValueDate, out.GeneratedAt, out.Tiers = latest.Format(time.DateOnly), generated, tiers
	return out
}

// pickTier is the tier a balance's top unit falls in: the highest
// threshold at or below the balance. Below every threshold it is the lowest
// tier; without thresholds it is the highest tier the broker put principal
// in on the value date.
func pickTier(tiers []rpc.CashInterestTier, balance float64) rpc.CashInterestTier {
	chosen, thresholds := -1, false
	for i, t := range tiers {
		if t.Threshold == nil {
			continue
		}
		thresholds = true
		if math.Abs(*t.Threshold) <= balance+1e-9 {
			chosen = i
		}
	}
	if !thresholds {
		for i, t := range tiers {
			if t.Principal != nil && *t.Principal != 0 {
				chosen = i
			}
		}
	}
	return tiers[max(chosen, 0)]
}

func AnnotateInterest(res *rpc.AccountResult, rows []InterestTierRow, sectionSeen bool, reason string, readAt, now time.Time) {
	annotate := func(row *rpc.CurrencyExposure) {
		var cash *float64
		if row.CashObserved {
			cash = new(row.CashCcy)
		}
		rates := InterestRatesFor(rows, sectionSeen, reason, wording.Code(row.Currency), cash, readAt, now)
		if rates.Debit.State != rpc.CashInterestStateAvailable && cash != nil && *cash < 0 {
			if day := interestChargedFrom(row.SettledCashSchedule, now); day != "" {
				rates.Debit.ChargedFrom = day
				rates.Debit.Reason = fmt.Sprintf("not charged yet: the broker charges interest on settled cash, and %s settles below zero on %s", wording.Code(row.Currency), day)
			}
		}
		row.Interest = &rates
	}
	for i := range res.CurrencyExposure {
		annotate(&res.CurrencyExposure[i])
	}
	if res.BaseCurrencyLedger != nil {
		annotate(res.BaseCurrencyLedger)
	}
}

// interestChargedFrom is the day a negative trade-date balance starts
// paying interest when it has not settled yet: on an admitted settlement
// schedule, today's settled point (the latest dated today or earlier, else
// the first) is not below zero and a later point is; it returns that later
// point's date. Anything else returns "", and the stale-row reason stands.
func interestChargedFrom(sched *rpc.SettledCashSchedule, now time.Time) string {
	if !scheduleAdmitted(sched) || len(sched.Points) == 0 {
		return ""
	}
	points := slices.Clone(sched.Points)
	slices.SortFunc(points, func(a, b rpc.SettledCashPoint) int { return cmp.Compare(a.Date, b.Date) })
	today := now.In(berlin()).Format(time.DateOnly)
	current := 0
	for i, p := range points {
		if p.Date <= today {
			current = i
		}
	}
	if points[current].Amount < 0 {
		return ""
	}
	for _, p := range points[current+1:] {
		if p.Amount < 0 {
			return p.Date
		}
	}
	return ""
}

func berlin() *time.Location {
	if loc, err := time.LoadLocation("Europe/Berlin"); err == nil {
		return loc
	}
	return time.UTC
}

// CreditSide is the credit side a sweep row and the policy check
// read; a currency whose rates were not read with the account says so.
func CreditSide(rates *rpc.CashInterestRates, ccy string) *rpc.CashInterestSide {
	if rates == nil {
		return &rpc.CashInterestSide{State: rpc.CashInterestStateUnavailable, Reason: fmt.Sprintf("the broker's %s rates were not read with the account", ccy)}
	}
	return rpc.CloneCashInterestSide(&rates.Credit)
}

// CreditWords is one line about a side for a row's details.
func CreditWords(side *rpc.CashInterestSide, ccy string) string {
	rate, reason := policyfiles.UsableCashRate(side, ccy)
	if rate == nil {
		return "cash rate unavailable: " + reason
	}
	return fmt.Sprintf("cash rate %s a year (broker, tier %s, value date %s)", policyfiles.PercentText(*rate), side.Tier, side.ValueDate)
}
