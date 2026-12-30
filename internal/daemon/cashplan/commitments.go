// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

type SendEvidence struct {
	Events orderbook.OrderJournalRows
	// Views are the orders Events fold into; nil folds them on use.
	Views    []rpc.OrderView
	Now      time.Time
	Endpoint string
}

// workingAttempt binds both commission and bond cash obligations
// to the latest exact send or modification, never an unused preview.
func workingAttempt(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []SendEvidence) (orderbook.OrderJournalEvent, bool) {
	if len(evidence) != 1 || evidence[0].Now.IsZero() || o.OrderID <= 0 || o.ConID <= 0 || o.OrderRef == "" || !o.ClientIDPresent || o.WhatIf {
		return orderbook.OrderJournalEvent{}, false
	}
	e := evidence[0]
	// Examine the latest attempted place/modify for this identity, including a
	// failed/ambiguous modify. Never fall back to an older matching fee bound.
	for ev := range e.Events.Backward() {
		if ev.ReservedOrderID != o.OrderID || ev.ClientID != o.ClientID || ev.Account != scope.Account || ev.Mode != scope.Mode || ev.Endpoint != e.Endpoint || ev.OrderRef != o.OrderRef {
			continue
		}
		if ev.Type != orderbook.OrderJournalEventSendAttempted && ev.Type != orderbook.OrderJournalEventModifyRequested {
			continue
		}
		if ev.At.IsZero() || ev.At.After(e.Now) || !marketcal.UTCDay(ev.At).Equal(marketcal.UTCDay(e.Now)) || ev.TIF != rpc.OrderTIFDay || o.TIF != rpc.OrderTIFDay ||
			ev.ConID != o.ConID || ev.SecType != o.SecType || wording.Code(ev.Currency) != wording.Code(o.Currency) || ev.Multiplier != o.Multiplier || ev.Exchange != o.Exchange ||
			!orderbook.OrderAlgorithmMatches(ev.AdaptivePriority, o.AdaptivePriority, o.AlgoStrategy, o.AlgoKnown) || ev.Action != o.Action || ev.OrderType != o.OrderType || ev.Quantity != o.TotalQuantity || ev.LimitPrice != o.LimitPrice || ev.TriggerMethod != o.TriggerMethod || ev.OutsideRTH != o.OutsideRth || ev.Trail != nil || ev.StrategyGroup != nil {
			return orderbook.OrderJournalEvent{}, false
		}
		return ev, true
	}
	return orderbook.OrderJournalEvent{}, false
}

func workingFee(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []SendEvidence) (float64, bool) {
	ev, ok := workingAttempt(o, scope, evidence)
	if !ok || ev.FeeUpper == nil || !finite(*ev.FeeUpper) || *ev.FeeUpper < 0 || *ev.FeeUpper == math.MaxFloat64 || wording.Code(ev.FeeCurrency) != wording.Code(o.Currency) || strings.TrimSpace(ev.FeeCurrency) == "" {
		return 0, false
	}
	// Retain the whole fee bound after a partial fill; pruning it proportionally
	// could lose a minimum commission. Already-paid fees are not credited back.
	return *ev.FeeUpper, true
}

// workingBondCommitment preserves the signed bond's units and
// accrued-interest bound. Security type alone never proves a zero coupon.
// Keep the whole accrued bound after a partial fill, as with the fee bound.
func workingBondCommitment(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []SendEvidence) (float64, bool) {
	if !isBond(o.SecType) || o.Action != rpc.OrderActionBuy || (o.OrderType != rpc.OrderTypeLMT && o.OrderType != "STP LMT") {
		return 0, false
	}
	ev, ok := workingAttempt(o, scope, evidence)
	if !ok || ev.Bond == nil {
		return 0, false
	}
	b := ev.Bond
	if !positiveFinite(b.FacePerUnit) || b.PriceConvention != rpc.BondPriceConventionPer100 ||
		!finite(b.AccruedBound) || b.AccruedBound < 0 || !positiveFinite(o.LimitPrice) {
		return 0, false
	}
	if b.Instrument == rpc.OrderBondInstrumentByIdentifier {
		if b.Coupon == nil || !finite(*b.Coupon) || *b.Coupon < 0 {
			return 0, false
		}
		coupon := *b.Coupon
		if b.AccruedBound < o.TotalQuantity*b.FacePerUnit*coupon/100 {
			return 0, false
		}
	} else {
		conv := bondline.ConventionOf(b.Instrument)
		if conv.PriceConvention != rpc.BondPriceConventionPer100 || conv.FacePerUnit != b.FacePerUnit || conv.QuantityUnit != b.QuantityUnit ||
			(b.Coupon != nil && *b.Coupon != 0) {
			return 0, false
		}
	}
	amount := orderbook.BrokerOrderRemaining(o)*o.LimitPrice*b.FacePerUnit/100 + b.AccruedBound
	return amount, positiveFinite(amount)
}

// An all-client broker snapshot may predate a local send. Its empty inventory
// cannot erase an unacknowledged or uncertain cash-consuming intent.
func holdUnacknowledgedBuys(out *Commitments, orders []ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence SendEvidence) {
	views := evidence.Views
	if views == nil {
		views = orderbook.BuildOrderViews(orderbook.JournalEventsOf(evidence.Events))
	}
	for _, view := range views {
		if !view.Open || !strings.EqualFold(view.Action, rpc.OrderActionBuy) || !viewInScope(view, scope) || view.Endpoint != evidence.Endpoint {
			continue
		}
		seen := false
		for _, order := range orders {
			if orderbook.BrokerOrderWorking(order) && orderbook.BrokerOrderMatchesView(order, view) {
				seen = true
				break
			}
		}
		if !seen {
			out.Unknown[""] = "a local buy intent is not reconciled with the current broker inventory, so cash commitments remain unknown"
			return
		}
	}
}

// Outstanding-order and queued-authorisation DTOs carry principal bounds,
// but no exact commission upper bound or fee currency. Preserve that principal
// diagnostic without treating it as a known total. An unknown fee can debit a
// different currency, so all new sweep work waits for those buys to resolve.
func outstandingFeesUnknown(out *Commitments, currency, source string) {
	if out.Unknown[currency] == "" {
		out.Unknown[currency] = fmt.Sprintf("%s buy in %s has no broker commission upper bound, so total committed cash is unknown", source, currency)
	}
	out.Unknown[""] = "an outstanding working or armed buy has no broker commission currency or upper bound, so fee-inclusive commitments are unknown"
}

// Commitments is the cash working buy orders and armed queued buys
// hold per currency. An unauthorised proposal or a prepared, unarmed queue
// entry is never a commitment.
type Commitments struct {
	Known      bool
	Reason     string
	Unknown    map[string]string
	ByCurrency map[string]float64
}

// cashMultiplier is the cash multiplier of one unit at its price: 1 for
// a stock or ETF share; for a bond, its currency's face per unit over 100
// (prices are per 100 of face, A5); the contract's own for anything else.
func cashMultiplier(secType string, multiplier int, ccy string) (float64, bool) {
	switch secType {
	case "STK", "STOCK", "ETF":
		return 1, true
	case "BOND", "BILL":
		conv, ok := bondline.LineConvention(secType, ccy)
		if !ok || conv.FacePerUnit <= 0 {
			return 0, false
		}
		return conv.FacePerUnit / 100, true
	}
	if multiplier > 0 {
		return float64(multiplier), true
	}
	return 0, false
}

func isBond(secType string) bool {
	return ibkrlib.IsBillOrBond(secType)
}

// QueuedBuy is what a queued buy may still take from its currency's cash.
type QueuedBuy struct {
	Currency, SecType       string
	Multiplier, MaxQuantity int
	WorstPrice              float64
}

// CommitmentsFrom is the pure half of Commitments. A working
// buy is valued at its fixed limit price, a bond's at its currency's bill
// convention; one with no price bound makes its currency unknown. A queued
// buy counts only while armed, held or sending, at its worst price. These
// observations need an exact, current durable send-attempt fee bound. Legacy
// records and external buys keep fee-inclusive commitments unknown.
func CommitmentsFrom(orders []ibkrlib.OrderLifecycleEvent, queued []QueuedBuy, scope stateio.BrokerScope, evidence ...SendEvidence) Commitments {
	out := Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}}
	if len(evidence) == 1 {
		holdUnacknowledgedBuys(&out, orders, scope, evidence[0])
	}
	for _, o := range orders {
		if !orderbook.BrokerOrderWorking(o) {
			continue
		}
		if account := strings.TrimSpace(o.Account); account != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		// A conversion moves cash between currencies whichever its side: a
		// working sell of EUR.USD spends EUR as surely as a buy spends USD.
		if strings.EqualFold(strings.TrimSpace(o.SecType), "CASH") {
			out.Unknown[""] = "a currency conversion is working at the broker, so committed cash is unknown until it fills or is cancelled"
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		ccy := wording.Code(o.Currency)
		secType := strings.ToUpper(strings.TrimSpace(o.SecType))
		fee, feeKnown := workingFee(o, scope, evidence)
		if !feeKnown {
			outstandingFeesUnknown(&out, ccy, "a working")
		}
		remaining := o.Remaining
		if remaining <= 0 {
			remaining = o.TotalQuantity - o.Filled
		}
		price := o.LimitPrice
		// A stop or trailing trigger is not an execution-price cap. Even a
		// trailing limit can ratchet its limit above the current snapshot, so
		// only a fixed limit bounds the cash this working buy can consume.
		orderType := strings.ToUpper(strings.TrimSpace(o.OrderType))
		bounded := orderType == "LMT" || orderType == "STP LMT"
		multiplier, multiplierOK := cashMultiplier(secType, o.Multiplier, ccy)
		switch {
		case ccy == "":
			out.Unknown[""] = "a working buy order carries no single currency, so committed cash is unknown"
		case isBond(secType) && !multiplierOK:
			out.Unknown[ccy] = fmt.Sprintf("a working bond buy in %s has no bill convention to value it, so committed cash is unknown", ccy)
		case !bounded || !positiveFinite(price) || !positiveFinite(remaining) || !multiplierOK:
			out.Unknown[ccy] = fmt.Sprintf("a working buy order in %s has no price bound, so the cash it commits is unknown", ccy)
		default:
			amount := remaining * price * multiplier
			if isBond(secType) {
				var known bool
				amount, known = workingBondCommitment(o, scope, evidence)
				if !known {
					out.Unknown[ccy] = "a working bond buy has no current bound for its principal and accrued interest, so committed cash is unknown"
					continue
				}
			}
			if !positiveFinite(amount) {
				out.Unknown[ccy] = fmt.Sprintf("a working buy order in %s has no finite cash commitment", ccy)
				continue
			}
			total := out.ByCurrency[ccy] + amount + fee
			if !positiveFinite(total) {
				out.Unknown[ccy] = fmt.Sprintf("working buy commitments in %s have no finite total", ccy)
				continue
			}
			out.ByCurrency[ccy] = total
		}
	}
	for _, q := range queued {
		ccy := q.Currency
		outstandingFeesUnknown(&out, ccy, "an armed queued")
		multiplier, ok := cashMultiplier(strings.ToUpper(strings.TrimSpace(q.SecType)), q.Multiplier, ccy)
		if ccy == "" || !ok || !positiveFinite(q.WorstPrice) || q.MaxQuantity <= 0 {
			out.Unknown[ccy] = "an armed queued buy has no currency, multiplier or worst price, so the cash it commits is unknown"
			continue
		}
		amount := float64(q.MaxQuantity) * q.WorstPrice * multiplier
		if !positiveFinite(amount) {
			out.Unknown[ccy] = "an armed queued buy has no finite cash commitment"
			continue
		}
		total := out.ByCurrency[ccy] + amount
		if !positiveFinite(total) {
			out.Unknown[ccy] = "working and armed queued buy commitments have no finite total"
			continue
		}
		out.ByCurrency[ccy] = total
	}
	return out
}

// PrincipalCommitted is the principal and bond accrued interest that
// working buy orders and armed queued buys hold per currency: what a conversion must leave in its
// funding currency so those buys do not turn it into a new debit. A buy
// without a fixed price bound makes its currency unknown. Commissions are
// small beside the cushion and are not counted, unlike the sweep's
// fee-inclusive commitments, which would hold leveling behind every resting
// buy whose fee bound Canary did not record.
func PrincipalCommitted(orders []ibkrlib.OrderLifecycleEvent, queued []QueuedBuy, scope stateio.BrokerScope, evidence ...SendEvidence) (map[string]float64, map[string]string) {
	committed, unknown := map[string]float64{}, map[string]string{}
	if len(evidence) == 1 {
		out := Commitments{Unknown: unknown}
		holdUnacknowledgedBuys(&out, orders, scope, evidence[0])
	}
	add := func(ccy, secType string, quantity, price float64, multiplier int, bounded bool) {
		mult, ok := cashMultiplier(secType, multiplier, ccy)
		amount := quantity * price * mult
		switch {
		case ccy == "":
			unknown[""] = "a working buy carries no currency, so the cash it commits is unknown"
		case !bounded || !ok || !positiveFinite(amount):
			unknown[ccy] = fmt.Sprintf("a working buy in %s has no price bound, so the cash it commits is unknown", ccy)
		default:
			committed[ccy] += amount
		}
	}
	for _, o := range orders {
		secType := strings.ToUpper(strings.TrimSpace(o.SecType))
		if !orderbook.BrokerOrderWorking(o) || secType == "CASH" || !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		if account := strings.TrimSpace(o.Account); account != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		if isBond(secType) {
			ccy := wording.Code(o.Currency)
			amount, known := workingBondCommitment(o, scope, evidence)
			if !known || ccy == "" || !positiveFinite(committed[ccy]+amount) {
				unknown[ccy] = "a working bond buy has no current bound for its principal and accrued interest, so committed cash is unknown"
			} else {
				committed[ccy] += amount
			}
			continue
		}
		remaining := o.Remaining
		if remaining <= 0 {
			remaining = o.TotalQuantity - o.Filled
		}
		orderType := strings.ToUpper(strings.TrimSpace(o.OrderType))
		add(wording.Code(o.Currency), secType, remaining, o.LimitPrice, o.Multiplier, orderType == "LMT" || orderType == "STP LMT")
	}
	for _, q := range queued {
		if isBond(q.SecType) {
			unknown[q.Currency] = "an armed bond buy has no bound for accrued interest, so committed cash is unknown"
			continue
		}
		add(q.Currency, strings.ToUpper(strings.TrimSpace(q.SecType)), float64(q.MaxQuantity), q.WorstPrice, q.Multiplier, true)
	}
	return committed, unknown
}

// AddStagedPrincipal adds the principal of each waiting staged buy
// (quantity x limit x multiplier) to committed, as PrincipalCommitted
// does for working buys. Commissions are not counted. A buy missing its
// currency, multiplier or positive limit leaves its currency unknown.
func AddStagedPrincipal(committed map[string]float64, unknown map[string]string, staged []rpc.StagedOrder) {
	for _, o := range staged {
		if !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		ccy := wording.Code(o.Currency)
		secType := "STK"
		if o.IsOption() || o.IsRoll() {
			secType = strings.ToUpper(strings.TrimSpace(o.SecType))
		}
		mult, ok := cashMultiplier(secType, o.Multiplier, ccy)
		amount := float64(o.Quantity) * o.LimitPrice * mult
		switch {
		case ccy == "":
			unknown[""] = "a staged buy waiting in TWS carries no currency, so the cash it commits is unknown"
		case !ok || !positiveFinite(amount):
			unknown[ccy] = fmt.Sprintf("a staged buy waiting in TWS in %s has no price bound, so the cash it commits is unknown", ccy)
		default:
			committed[ccy] += amount
		}
	}
}
