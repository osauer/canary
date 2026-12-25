// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The upper bound is stored in the same transaction as the exact send or
// modification attempt. An unused preview therefore cannot certify a working
// order. Legacy records remain unknown; no commission is guessed on upgrade.
func attachOrderFeeBound(ev *orderbook.OrderJournalEvent, whatIf rpc.OrderWhatIfResult) {
	if fee, ok := cashSweepFeeUpper(&rpc.OrderPreviewResult{WhatIf: whatIf}, ev.Currency); ok {
		ev.FeeUpper, ev.FeeCurrency = new(fee), normCcy(ev.Currency)
	}
}

type cashSweepFeeEvidence struct {
	Events orderbook.OrderJournalRows
	// Views are the orders Events fold into; nil folds them on use.
	Views    []rpc.OrderView
	Now      time.Time
	Endpoint string
}

// cashSweepWorkingAttempt binds both commission and bond cash obligations
// to the latest exact send or modification, never an unused preview.
func cashSweepWorkingAttempt(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []cashSweepFeeEvidence) (orderbook.OrderJournalEvent, bool) {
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
		if ev.At.IsZero() || ev.At.After(e.Now) || !bondline.Day(ev.At).Equal(bondline.Day(e.Now)) || ev.TIF != rpc.OrderTIFDay || o.TIF != rpc.OrderTIFDay ||
			ev.ConID != o.ConID || ev.SecType != o.SecType || normCcy(ev.Currency) != normCcy(o.Currency) || ev.Multiplier != o.Multiplier || ev.Exchange != o.Exchange ||
			!orderbook.OrderAlgorithmMatches(ev.AdaptivePriority, o.AdaptivePriority, o.AlgoStrategy, o.AlgoKnown) || ev.Action != o.Action || ev.OrderType != o.OrderType || ev.Quantity != o.TotalQuantity || ev.LimitPrice != o.LimitPrice || ev.TriggerMethod != o.TriggerMethod || ev.OutsideRTH != o.OutsideRth || ev.Trail != nil || ev.StrategyGroup != nil {
			return orderbook.OrderJournalEvent{}, false
		}
		return ev, true
	}
	return orderbook.OrderJournalEvent{}, false
}

func cashSweepWorkingFee(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []cashSweepFeeEvidence) (float64, bool) {
	ev, ok := cashSweepWorkingAttempt(o, scope, evidence)
	if !ok || ev.FeeUpper == nil || !finiteProtectionOptionPolicyValue(*ev.FeeUpper) || *ev.FeeUpper < 0 || *ev.FeeUpper == math.MaxFloat64 || normCcy(ev.FeeCurrency) != normCcy(o.Currency) || strings.TrimSpace(ev.FeeCurrency) == "" {
		return 0, false
	}
	// Retain the whole fee bound after a partial fill; pruning it proportionally
	// could lose a minimum commission. Already-paid fees are not credited back.
	return *ev.FeeUpper, true
}

// cashSweepWorkingBondCommitment preserves the signed bond's units and
// accrued-interest bound. Security type alone never proves a zero coupon.
// Keep the whole accrued bound after a partial fill, as with the fee bound.
func cashSweepWorkingBondCommitment(o ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence []cashSweepFeeEvidence) (float64, bool) {
	if !cashSweepBondSecType(o.SecType) || o.Action != rpc.OrderActionBuy || (o.OrderType != rpc.OrderTypeLMT && o.OrderType != "STP LMT") {
		return 0, false
	}
	ev, ok := cashSweepWorkingAttempt(o, scope, evidence)
	if !ok || ev.Bond == nil {
		return 0, false
	}
	b := ev.Bond
	if !positiveFinite(b.FacePerUnit) || b.PriceConvention != rpc.BondPriceConventionPer100 ||
		!finiteProtectionOptionPolicyValue(b.AccruedBound) || b.AccruedBound < 0 || !positiveFinite(o.LimitPrice) {
		return 0, false
	}
	if b.Instrument == rpc.OrderBondInstrumentByIdentifier {
		if b.Coupon == nil || !finiteProtectionOptionPolicyValue(*b.Coupon) || *b.Coupon < 0 {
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
func cashSweepUnacknowledgedBuyGuard(out *cashSweepCommitments, orders []ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, evidence cashSweepFeeEvidence) {
	views := evidence.Views
	if views == nil {
		views = orderbook.BuildOrderViews(orderbook.JournalEventsOf(evidence.Events))
	}
	for _, view := range views {
		if !view.Open || !strings.EqualFold(view.Action, rpc.OrderActionBuy) || !orderViewMatchesBrokerScope(view, scope) || view.Endpoint != evidence.Endpoint {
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
