// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bookdelta

import (
	"fmt"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// legDesc names a held row in a refusal, an option leg as the
// Rulebook describes it (OptionDesc).
func legDesc(row rpc.PositionView, isOption bool) string {
	if !isOption {
		return "the " + strings.ToUpper(strings.TrimSpace(row.Symbol)) + " stock line"
	}
	return "the " + OptionDesc(row) + " option line"
}

// Measure measures the underlying symbol names and the whole
// book from one positions read: every held equity and option leg, in base
// currency, with the deltas the daemon's risk verdicts use, in one pass.
// A held index future counts in the book at its contract value. Any line
// that cannot be measured leaves the evidence not current, saying which
// line. changes are the held contracts the order touches. The book leaves the
// protective puts out unless the order sells one.
func Measure(pos *rpc.PositionsResult, scope stateio.BrokerScope, symbol string, changes []Change, protective func(rpc.PositionView) bool) Evidence {
	underlying := strings.ToUpper(strings.TrimSpace(symbol))
	ev := Evidence{Underlying: underlying, Legs: map[int]Leg{}, Cover: Coverage{Shares: map[int]float64{}}}
	switch {
	case underlying == "" || len(changes) == 0 || changes[0].ConID <= 0:
		ev.Reason = "the order names no held position"
		return ev
	case pos == nil || !stateio.AccountDataCurrent(pos.Authority):
		ev.Reason = "Canary has no current positions; preview again"
		return ev
	case !strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountID), strings.TrimSpace(scope.Account)) ||
		!strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountMode), strings.TrimSpace(scope.Mode)):
		ev.Reason = "the positions Canary read are not this account's; preview again"
		return ev
	case pos.Portfolio == nil || wording.Code(pos.Portfolio.BaseCurrency) == "":
		ev.Reason = "the account base currency is unknown"
		return ev
	}
	ev.BaseCurrency = wording.Code(pos.Portfolio.BaseCurrency)
	wanted := make(map[int]struct{}, len(changes))
	for _, change := range changes {
		wanted[change.ConID] = struct{}{}
	}
	sellsProtection := slices.ContainsFunc(pos.Options, func(row rpc.PositionView) bool {
		_, want := wanted[row.ConID]
		return want && protective(row)
	})
	visit := func(row rpc.PositionView, isOption bool) string {
		if row.Quantity == 0 {
			return ""
		}
		base, why := LegBase(row, isOption, ev.BaseCurrency)
		if why != "" {
			return legDesc(row, isOption) + " " + why
		}
		if isOption && !sellsProtection && protective(row) {
			ev.ProtectionLeftOut += base
		} else {
			ev.BookBefore += base
		}
		if !strings.EqualFold(strings.TrimSpace(row.Symbol), underlying) {
			return ""
		}
		ev.NetBefore += base
		if isOption {
			ev.Cover.Options = append(ev.Cover.Options, CoverLeg{ConID: row.ConID, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Expiry: row.Expiry, Quantity: row.Quantity, Multiplier: float64(OptionMultiplier(row))})
		} else {
			ev.Cover.Shares[row.ConID] += row.Quantity
		}
		if _, want := wanted[row.ConID]; want {
			if _, dup := ev.Legs[row.ConID]; dup {
				return legDesc(row, isOption) + " appears twice in the positions"
			}
			ev.Legs[row.ConID] = Leg{Quantity: row.Quantity, UnitBase: base / row.Quantity}
		}
		return ""
	}
	for _, row := range pos.Stocks {
		if ibkrlib.IsBillOrBond(row.SecType) || strings.EqualFold(strings.TrimSpace(row.SecType), "CASH") {
			continue // bills, bonds and conversions carry no equity delta
		}
		if !rpc.PositionQuotesAsStock(row) {
			if row.Quantity == 0 {
				continue
			}
			if base, why, ok := IndexFutureBase(row, ev.BaseCurrency); ok && !strings.EqualFold(strings.TrimSpace(row.Symbol), underlying) {
				if why != "" {
					ev.Reason = why
					return ev
				}
				ev.BookBefore += base
				continue
			}
			// Any other future, an index, CFD, fund or warrant row carries
			// delta the daemon does not measure: it keeps the cap and is named.
			ev.Reason = fmt.Sprintf("the %s %s line is not a stock, ETF or option, so Canary has no delta for it",
				strings.ToUpper(strings.TrimSpace(row.Symbol)), strings.ToUpper(strings.TrimSpace(row.SecType)))
			return ev
		}
		if why := visit(row, false); why != "" {
			ev.Reason = why
			return ev
		}
	}
	for _, row := range pos.Options {
		if why := visit(row, true); why != "" {
			ev.Reason = why
			return ev
		}
	}
	for _, change := range changes {
		if _, ok := ev.Legs[change.ConID]; !ok {
			ev.Reason = ContractDesc(change.Contract) + " is not a held position; preview again"
			return ev
		}
	}
	ev.Current = true
	return ev
}
