// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"errors"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

var ErrFillsUnknown = errors.New("cash ledger fill evidence is unavailable")

func FillCutoff(views []rpc.OrderView, events orderbook.OrderEventRows, scope stateio.BrokerScope, now time.Time) (time.Time, error) {
	if !scope.Concrete() || now.IsZero() {
		return time.Time{}, ErrFillsUnknown
	}
	var cutoff time.Time
	for _, view := range views {
		// A positively different account or mode cannot affect this scope. An
		// unstamped identity with fill or uncertain-send evidence cannot be ignored.
		if stateio.BrokerScopeAccountConcrete(view.Account) && !strings.EqualFold(strings.TrimSpace(view.Account), strings.TrimSpace(scope.Account)) ||
			(view.Mode == rpc.AccountModePaper || view.Mode == rpc.AccountModeLive) && !strings.EqualFold(strings.TrimSpace(view.Mode), strings.TrimSpace(scope.Mode)) {
			continue
		}
		uncertain := view.SendState == orderbook.OrderSendStateUncertainSend || view.SendState == orderbook.OrderSendStateSendAttempted ||
			view.LifecycleStatus == rpc.OrderLifecycleUnknownReconcileRequired
		if uncertain || math.IsNaN(view.Filled) || math.IsInf(view.Filled, 0) || view.Filled < 0 {
			return time.Time{}, ErrFillsUnknown
		}
		filled := 0.0
		var receipt time.Time
		executions := map[string]bool{}
		for event := range events.Of(orderbook.OrderViewKey(view)) {
			if math.IsNaN(event.Filled) || math.IsInf(event.Filled, 0) || event.Filled < 0 {
				return time.Time{}, ErrFillsUnknown
			}
			if event.Filled == 0 {
				continue
			}
			if event.Type != orderbook.OrderJournalEventStatusUpdated && event.Type != orderbook.OrderJournalEventBrokerAcknowledged {
				// Bookkeeping can repeat a known cumulative quantity, never confirm
				// a new fill or supply its receipt time.
				if event.Filled > filled {
					return time.Time{}, ErrFillsUnknown
				}
				continue
			}
			if !(stateio.BrokerScope{Account: view.Account, Mode: view.Mode}).Concrete() ||
				!strings.EqualFold(strings.TrimSpace(event.Account), strings.TrimSpace(scope.Account)) ||
				!strings.EqualFold(strings.TrimSpace(event.Mode), strings.TrimSpace(scope.Mode)) ||
				event.At.IsZero() || event.At.After(now) || event.Filled < filled {
				return time.Time{}, ErrFillsUnknown
			}
			if event.Filled > filled || event.ExecID != "" && !executions[event.ExecID] {
				if event.At.Before(receipt) {
					return time.Time{}, ErrFillsUnknown
				}
				// At is the local durable callback receipt. ExecTime is broker text
				// and cannot move this safety frontier backwards.
				if event.At.After(cutoff) {
					cutoff = event.At.UTC()
				}
				filled = event.Filled
				receipt = event.At.UTC()
				if event.ExecID != "" {
					executions[event.ExecID] = true
				}
			}
		}
		if view.Filled != filled {
			return time.Time{}, ErrFillsUnknown
		}
	}
	return cutoff, nil
}

// Proposal generation reads account cash before positions and working orders.
// Recheck at consumption, after those reads, so a newly filled buy cannot lose
// its commitment while retained pre-fill supplemental cash still funds a sweep.
// fillCutoff reads the newest confirmed fill, only when some cash needs it.
func DropPreFillCash(acct *rpc.AccountResult, scope rpc.AccountDataScope, in *Input, now time.Time, fillCutoff func() (time.Time, error)) {
	if acct == nil || in == nil || in.LedgerReason != "" {
		return
	}
	hasWeb := acct.BaseCurrencyLedger != nil && acct.BaseCurrencyLedger.WebCash != nil
	hasSchedule := acct.BaseCurrencyLedger != nil && scheduleAdmitted(acct.BaseCurrencyLedger.SettledCashSchedule)
	for _, row := range acct.CurrencyExposure {
		hasWeb = hasWeb || row.WebCash != nil
		hasSchedule = hasSchedule || scheduleAdmitted(row.SettledCashSchedule)
	}
	if !hasWeb && !hasSchedule {
		return // Native ledger settlement observations have their own authority.
	}
	if acct.Authority == nil || acct.Authority.Scope != scope {
		in.LedgerReason = "supplemental cash belongs to a different proposal account/mode"
		return
	}
	cutoff, err := fillCutoff()
	if err == nil && !cutoff.IsZero() && (acct.Authority.AsOf.IsZero() || acct.Authority.AsOf.Before(cutoff)) {
		in.LedgerReason = "TWS cash snapshot predates a confirmed fill observed during proposal generation; wait for post-fill broker balances"
		return
	}
	apply := func(row rpc.CurrencyExposure) {
		dropWeb := row.WebCash != nil && (err != nil || !cutoff.IsZero() && row.WebCash.AsOf.Before(cutoff))
		// Offsetting fills can leave trade-date cash unchanged while introducing
		// an interim settled debit. The schedule's own receipt, not only the
		// account snapshot, must therefore cover the durable fill frontier.
		scheduleReason := ""
		if schedule := row.SettledCashSchedule; scheduleAdmitted(schedule) {
			switch {
			case err != nil:
				scheduleReason = "TWS's settlement schedule cannot be checked against cash-affecting fills during proposal generation"
			case schedule.ReceivedAt.IsZero():
				scheduleReason = "TWS's settlement schedule has no receipt time to check against cash-affecting fills"
			case !cutoff.IsZero() && schedule.ReceivedAt.Before(cutoff):
				scheduleReason = "TWS's settlement schedule predates a confirmed fill; wait for a post-fill settlement schedule"
			}
		}
		dropSchedule := scheduleReason != ""
		if !dropWeb && !dropSchedule {
			return
		}
		ccy := wording.Code(row.Currency)
		if _, ok := in.Ledger[ccy]; !ok {
			return
		}
		// Removing an unusable supplement cannot manufacture native settlement
		// evidence. A separately observed native value can still be used.
		if dropSchedule {
			row.SettledCashSchedule = &rpc.SettledCashSchedule{Status: rpc.SettledCashScheduleHeld,
				Reason: scheduleReason}
		}
		if dropWeb {
			row.WebCash = nil
		}
		native := observeCash(row, acct, now)
		if native.Settled == nil && dropWeb {
			native.SettledReason = "supplemental cash predates a confirmed fill observed during proposal generation"
			if err != nil {
				native.SettledReason = "supplemental cash cannot validate cash-affecting fill continuity during proposal generation"
			}
		}
		in.Ledger[ccy] = native
	}
	for _, row := range acct.CurrencyExposure {
		if wording.Code(row.Currency) != wording.Code(acct.BaseCurrency) {
			apply(row)
		}
	}
	if row := acct.BaseCurrencyLedger; row != nil {
		apply(*row)
	}
}
