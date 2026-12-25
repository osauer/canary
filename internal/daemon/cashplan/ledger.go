// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/ibkrledger"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func scheduleAdmitted(s *rpc.SettledCashSchedule) bool {
	return s != nil && s.Status == rpc.SettledCashScheduleAdmitted
}

func observeCash(row rpc.CurrencyExposure, account *rpc.AccountResult, now time.Time) LedgerRow {
	out := LedgerRow{Observed: row.CashObserved, TradeDate: row.CashCcy, ExchangeRate: row.ExchangeRate, Settled: cloneFloat64Ptr(row.SettledCashCcy),
		Interest: rpc.CloneCashInterestRates(row.Interest)}
	if out.Settled != nil {
		out.SettledSourceKind = "native_tws_ledger"
	}
	if schedule := row.SettledCashSchedule; schedule != nil {
		// An admitted schedule's low is TWS's own per-currency settled cash.
		// A held one says why, unless the ledger already supplied a value.
		switch {
		case schedule.Status == rpc.SettledCashScheduleAdmitted && schedule.Low != nil && finite(*schedule.Low):
			low := *schedule.Low
			out.SettledSourceKind = "native_tws_settlement_schedule"
			if out.Settled != nil {
				low = min(low, *out.Settled)
				out.SettledSourceKind = "minimum_of_native_tws_ledger_and_schedule"
			}
			out.Settled = new(low)
		case out.Settled == nil:
			out.SettledReason = nonEmptyString(schedule.Reason, "TWS's settlement schedule was not admitted")
		}
	}
	native := out.Settled != nil
	if wording.Code(row.Currency) == wording.Code(account.BaseCurrency) {
		out.ExchangeRate = 1
	}
	if web := row.WebCash; web != nil {
		out.WebCashOriginalAsOf = web.AsOf
		if account.Authority == nil || web.Scope != account.Authority.Scope || web.Currency != wording.Code(row.Currency) ||
			web.AsOf.IsZero() || web.AsOf.After(now) || now.Sub(web.AsOf) > ibkrledger.MaxAge ||
			!finite(web.CashBalance) || !finite(web.SettledCash) {
			out.SettledReason = "supplemental broker cash evidence is stale or outside the current account/mode"
		} else {
			// Different broker channels can lag one another. None can increase
			// the spending capacity beyond any of the current cash observations.
			out.TradeDate = min(out.TradeDate, web.CashBalance)
			settled := web.SettledCash
			if out.Settled != nil {
				settled = min(settled, *out.Settled)
			}
			out.Settled = new(settled)
			out.WebCashOriginalAsOf = web.AsOf
			out.SettledSourceKind = "native_web_ledger"
			if native {
				out.SettledSourceKind = "minimum_of_native_tws_and_web_ledgers"
			}
		}
	} else if out.Settled == nil && account.CashLedger != nil {
		out.SettledReason = "supplemental broker cash evidence unavailable: " + nonEmptyString(account.CashLedger.Reason, "no explicit row for "+wording.Code(row.Currency))
	}
	return out
}

// AnnotateLedgerCash records which ledger rows carried a cash balance and
// adds the base currency's own ledger row, which CurrencyExposure leaves out.
// The cash sweep reads cash per currency only through these two
// (internal-docs/design/cash-sweep.md): a zero that was never observed must
// not read as zero cash.
func AnnotateLedgerCash(res *rpc.AccountResult, ledger map[string]broker.CurrencyLedger, raw map[string]string) {
	if res == nil {
		return
	}
	for i := range res.CurrencyExposure {
		res.CurrencyExposure[i].CashObserved = ledgerCashObserved(raw, res.CurrencyExposure[i].Currency)
		res.CurrencyExposure[i].SettledCashCcy = ledgerSettledCash(ledger, res.CurrencyExposure[i].Currency)
	}
	base := wording.Code(res.BaseCurrency)
	if base == "" {
		return
	}
	for ccy, row := range ledger {
		if wording.Code(ccy) != base {
			continue
		}
		res.BaseCurrencyLedger = &rpc.CurrencyExposure{
			Currency:             base,
			NetLiquidationCcy:    row.NetLiquidationByCurrency,
			CashCcy:              row.CashBalance,
			StockMarketValueCcy:  row.StockMarketValue,
			OptionMarketValueCcy: row.OptionMarketValue,
			UnrealizedPnLCcy:     row.UnrealizedPnL,
			RealizedPnLCcy:       row.RealizedPnL,
			ExchangeRate:         1,
			NetLiquidationBase:   row.NetLiquidationByCurrency,
			CashObserved:         ledgerCashObserved(raw, base),
			SettledCashCcy:       ledgerSettledCash(ledger, base),
		}
		return
	}
}

// settledScheduleTolerance is how far, in currency units, a
// schedule's final balance may sit from current trade-date cash and still
// describe the same account state. TWS rounds stream cash to whole units; a gap
// within this bound moves the admitted low by no more than the gap itself.
const settledScheduleTolerance = 1.0

// AnnotateSettledSchedules judges TWS's per-currency settled-cash
// schedules (SettledCashByDate) from the account stream against the snapshot's
// trade-date cash. A schedule that ends at current trade-date cash describes
// the current account state, so its lowest balance is the most the currency
// can spend without a settled debit on any date. A mismatch (a fill TWS has
// not re-sent yet, a truncated schedule), a stream that is not completely
// downloaded or an invalid value is held, with the reason.
func AnnotateSettledSchedules(res *rpc.AccountResult, capture *ibkrlib.SettledCashScheduleCapture) {
	if res == nil || capture == nil {
		return
	}
	apply := func(row *rpc.CurrencyExposure) {
		if s, ok := capture.Schedules[wording.Code(row.Currency)]; ok {
			row.SettledCashSchedule = judgeSettledSchedule(*row, s, capture)
		}
	}
	for i := range res.CurrencyExposure {
		apply(&res.CurrencyExposure[i])
	}
	if res.BaseCurrencyLedger != nil {
		apply(res.BaseCurrencyLedger)
	}
}

func judgeSettledSchedule(row rpc.CurrencyExposure, s ibkrlib.SettledCashSchedule, capture *ibkrlib.SettledCashScheduleCapture) *rpc.SettledCashSchedule {
	out := &rpc.SettledCashSchedule{Status: rpc.SettledCashScheduleHeld, ReceivedAt: s.ReceivedAt.UTC(),
		Points: settledCashPoints(s.Points), SegmentPoints: settledCashPoints(s.SegmentPoints)}
	ccy := wording.Code(row.Currency)
	switch {
	case capture.StreamStatus != "initial_complete":
		out.Reason = "the TWS account stream is " + strings.ReplaceAll(capture.StreamStatus, "_", " ")
	case capture.Truncated:
		out.Reason = "TWS sent more settlement schedules than Canary keeps"
	case s.Status != "observed" || len(s.Points) == 0:
		out.Reason = "TWS's " + ccy + " settlement schedule is invalid: " + nonEmptyString(s.Reason, "no points")
	case !row.CashObserved || !finite(row.CashCcy):
		out.Reason = "no current " + ccy + " trade-date cash to reconcile TWS's settlement schedule with"
	case math.Abs(s.Points[len(s.Points)-1].Amount-row.CashCcy) > settledScheduleTolerance:
		out.Reason = "TWS's " + ccy + " settlement schedule does not end at current trade-date cash; waiting for TWS's next account update"
	default:
		low := s.Points[0].Amount
		for _, p := range slices.Concat(s.Points, s.SegmentPoints) {
			low = min(low, p.Amount)
		}
		out.Status, out.Low = rpc.SettledCashScheduleAdmitted, new(low)
	}
	return out
}

func settledCashPoints(in []ibkrlib.SettledCashPoint) []rpc.SettledCashPoint {
	if len(in) == 0 {
		return nil
	}
	out := make([]rpc.SettledCashPoint, 0, len(in))
	for _, p := range in {
		out = append(out, rpc.SettledCashPoint{Date: p.Date.Format(time.DateOnly), Amount: p.Amount})
	}
	return out
}

// ledgerSettledCash is a currency's SettledCash from the typed ledger, nil
// when the gateway sent none. That $LEDGER:ALL sends it per currency is an
// assumption the post-install proof checks (internal-docs/design/cash-sweep.md).
func ledgerSettledCash(ledger map[string]broker.CurrencyLedger, ccy string) *float64 {
	ccy = wording.Code(ccy)
	for key, row := range ledger {
		if wording.Code(key) == ccy && ccy != "" && row.SettledCashObserved {
			return new(row.SettledCash)
		}
	}
	return nil
}

// ledgerCashObserved reports whether the raw account summary carried a
// parsable CashBalance for ccy in any ledger dialect: the bare tag, the
// gateway's "$LEDGER-" prefix, or the one-shot storage namespace all end in
// "CashBalance_<CCY>". CashBalance is never an account-level tag, so the
// suffix alone identifies a ledger cash row.
func ledgerCashObserved(raw map[string]string, ccy string) bool {
	ccy = wording.Code(ccy)
	if ccy == "" {
		return false
	}
	suffix := "CASHBALANCE_" + ccy
	for k, v := range raw {
		if !strings.HasSuffix(strings.ToUpper(k), suffix) {
			continue
		}
		if _, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return true
		}
	}
	return false
}

func CashLike(bucket *policyfiles.CashSweep, acct *rpc.AccountResult, pos *rpc.PositionsResult, positionsCurrent bool) ([]rpc.BriefCashCurrency, string, bool) {
	var in Input
	ReadCash(&in, bucket, acct, pos, time.Now().UTC())
	if in.LedgerReason != "" {
		return nil, in.LedgerReason, true
	}
	ledger, holdings, unclassified := in.Ledger, in.Holdings, in.Unclassified
	rows := []rpc.BriefCashCurrency{}
	for _, ccy := range Currencies(bucket, in) {
		row := rpc.BriefCashCurrency{Currency: ccy}
		if l, ok := ledger[ccy]; ok && l.Observed {
			row.Cash = new(l.TradeDate)
		}
		if positionsCurrent && nonEmptyString(unclassified[ccy], unclassified[""]) == "" {
			equivalents := 0.0
			for _, h := range holdings[ccy] {
				equivalents += h.MarketValue
			}
			row.CashEquivalents = new(equivalents)
		}
		if row.Cash != nil && row.CashEquivalents != nil {
			row.CashLike = new(*row.Cash + *row.CashEquivalents)
		}
		rows = append(rows, row)
	}
	return rows, "", true
}

// LedgerRow is one currency's cash observation from the account
// ledger. Observed false means the row carried no cash balance; Settled is
// the ledger's SettledCash, nil when the gateway sent none.
type LedgerRow struct {
	WebCashOriginalAsOf time.Time
	SettledSourceKind   string
	Observed            bool
	TradeDate           float64
	// ExchangeRate is base units per unit of this currency; 1 for the base.
	ExchangeRate  float64
	Settled       *float64
	SettledReason string
	// Interest is the broker's rates on this currency from the account read.
	Interest *rpc.CashInterestRates
}

// ReadCash fills the cash part of the planner's input from the
// account and positions reads: the account ledger as the sweep reads it
// (LedgerAt) and the classified cash equivalents per currency
// (classify). Every reader of the sweep's cash shares it: the
// proposal engine, the brief's cash row and the cash settings facts, so they
// list the same currencies (Currencies) and read the same balances.
func ReadCash(in *Input, bucket *policyfiles.CashSweep, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time) {
	in.Holdings, in.Unclassified = classify(bucket, pos)
	in.BaseCurrency, in.Ledger, in.LedgerReason = LedgerAt(acct, now)
}

// NetLiquidation is the account's net liquidation value in base currency from
// a current account read for the connected account; nil otherwise.
func NetLiquidation(acct *rpc.AccountResult) *float64 {
	if acct == nil || !stateio.AccountDataCurrent(acct.Authority) || acct.AccountID != acct.Authority.Scope.AccountID ||
		acct.Authority.Fields == nil || !acct.Authority.Fields.NetLiquidation || !positiveFinite(acct.NetLiquidation) {
		return nil
	}
	return new(acct.NetLiquidation)
}

func LedgerAt(acct *rpc.AccountResult, now time.Time) (string, map[string]LedgerRow, string) {
	if acct == nil || !stateio.AccountDataCurrent(acct.Authority) || acct.AccountID != acct.Authority.Scope.AccountID {
		return "", nil, "the account summary is not current for the connected account; cash is unavailable, not zero"
	}
	fields := acct.Authority.Fields
	base := wording.Code(acct.BaseCurrency)
	if fields == nil || !fields.BaseCurrency || !fields.CurrencyExposure || base == "" {
		return base, nil, "the account's per-currency ledger is not proven current; cash is unavailable, not zero"
	}
	ledger := map[string]LedgerRow{}
	for _, row := range acct.CurrencyExposure {
		if ccy := wording.Code(row.Currency); ccy != "" && ccy != base {
			ledger[ccy] = observeCash(row, acct, now)
		}
	}
	if row := acct.BaseCurrencyLedger; row != nil {
		ledger[base] = observeCash(*row, acct, now)
	}
	return base, ledger, ""
}
