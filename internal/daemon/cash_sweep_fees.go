// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cashSweepFeeUpper uses only the exact draft's accepted broker WhatIf.
// MinCommission is a lower bound, and a foreign-currency figure cannot
// protect this currency's cash. Zero is usable only when the broker
// explicitly reports it. When the broker sends a commission in the cash
// currency and no min/max envelope at all (a fixed-rate fee, as for EUR
// bills), that commission is the bound; the caller still checks principal
// plus fee against free cash. A worse real
// fee leaves the currency that much under its kept cash, never in debt
// beyond it.
func cashSweepFeeUpper(preview *rpc.OrderPreviewResult, currency string) (float64, bool) {
	if preview == nil || preview.WhatIf.Status != rpc.OrderWhatIfStatusAccepted || !preview.WhatIf.Available {
		return 0, false
	}
	m := preview.WhatIf.Margin
	if m == nil || normCcy(currency) == "" || normCcy(m.CommissionCurrency) != normCcy(currency) {
		return 0, false
	}
	valid := func(n float64) bool { return n >= 0 && finiteProtectionOptionPolicyValue(n) && n != math.MaxFloat64 }
	if m.MaxCommission == nil {
		if m.MinCommission != nil || m.Commission == nil || !valid(*m.Commission) {
			return 0, false
		}
		return *m.Commission, true
	}
	upper := *m.MaxCommission
	if !valid(upper) {
		return 0, false
	}
	for _, estimate := range []*float64{m.Commission, m.MinCommission} {
		if estimate != nil && (!valid(*estimate) || *estimate > upper) {
			return 0, false
		}
	}
	if m.Commission != nil && m.MinCommission != nil && *m.Commission < *m.MinCommission {
		return 0, false
	}
	return upper, true
}

func cashSweepFeeReserveBlockers(preview *rpc.OrderPreviewResult, principal, free float64, currency string) []rpc.TradingBlocker {
	fee, known := cashSweepFeeUpper(preview, currency)
	if !known {
		return []rpc.TradingBlocker{{Code: "cash_sweep_fees_unknown",
			Message: "the sweep buy has no consistent broker WhatIf maximum commission in its cash currency; protected cash cannot be verified",
			Action:  "Refresh and preview again with an accepted broker fee upper bound in the bill's currency."}}
	}
	total := principal + fee
	if !positiveFinite(total) || total > free+cashplan.MoneyEpsilon {
		return []rpc.TradingBlocker{{Code: "cash_sweep_cost_above_free_cash",
			Message: fmt.Sprintf("the sweep buy costs %s at its limit plus maximum broker commission %s, above the free cash %s", proposalrow.FormatMoney(principal, currency), proposalrow.FormatMoney(fee, currency), proposalrow.FormatMoney(free, currency)),
			Action:  "Preview a smaller sweep buy that leaves the configured cash reserve after commission."}}
	}
	return nil
}

// The upper bound is stored in the same transaction as the exact send or
// modification attempt. An unused preview therefore cannot certify a working
// order. Legacy records remain unknown; no commission is guessed on upgrade.
func attachOrderFeeBound(ev *orderbook.OrderJournalEvent, whatIf rpc.OrderWhatIfResult) {
	if fee, ok := cashSweepFeeUpper(&rpc.OrderPreviewResult{WhatIf: whatIf}, ev.Currency); ok {
		ev.FeeUpper, ev.FeeCurrency = new(fee), normCcy(ev.Currency)
	}
}

// noteSweepFee records a fresh invest preview's fee bound per unit of face.
func (e *proposalEngine) noteSweepFee(ctx context.Context, prop rpc.TradeProposal, preview *rpc.OrderPreviewResult, now time.Time) {
	s := prop.CashSweep
	if e == nil || s == nil || s.Side != rpc.CashSweepSideInvest || preview == nil || preview.Draft.Bond == nil {
		return
	}
	fee, ok := cashSweepFeeUpper(preview, s.Currency)
	face := float64(preview.Draft.Quantity) * preview.Draft.Bond.FacePerUnit
	if !ok || !positiveFinite(face) {
		return
	}
	err := e.sweepFees.Note(ctx, cashplan.BillUnitKey(s.Currency, s.Instrument), cashplan.FeeRate{PerFace: fee / face, ObservedAt: now.UTC()})
	if err != nil && e.server != nil && e.server.logger != nil {
		e.server.logger.Warnf("cash sweep fee rate kept in memory only: %v", err)
	}
}
