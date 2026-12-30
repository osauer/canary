// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package optionroll is what makes an order a roll: one combination that
// sells an option the book holds long and buys the same number of a later
// expiry, on the same underlying and of the same right, at a net price paid
// (internal-docs/design/order-staging.md, "What bounds a roll"). It exists
// only as a staged order.
//
// It is its own kind of order. It is no strategy add, open or reduction: no
// strategy group is needed, and a reading as "fewer units" would call it a
// reduction and pass every gate that asks. Its position effect is assigned
// (Impact), never derived from a quantity, and riskAddingOrder counts it
// as adding risk: it adds the net price paid.
//
// How it is judged: the net price paid is the order's size for the notional
// cap and the premium limits, the option contract cap reads each leg's
// quantity, and one that fits the notional cap in force passes the drawdown
// brake (stagedRollPasses in the daemon). Nothing else is exempt.
//
// The request names two contracts and a price. What makes it a roll is read
// from the broker's positions, its open orders, the order journal and the
// staging record, at the review, at admission and at the last check before
// the frame. An input that is missing, stale or in disagreement refuses the
// order; it is never judged as something else.
package optionroll

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// ContractsRefusal says why two option contracts do not form a roll, by
// their own terms; nil when they do.
func ContractsRefusal(sell, buy rpc.ContractParams) error {
	switch {
	case code(sell.Symbol) == "" || code(sell.Symbol) != code(buy.Symbol):
		return errors.New("both options must be on the same underlying")
	case !strings.EqualFold(sell.Right, buy.Right):
		return errors.New("a call rolls into a call and a put into a put")
	case code(sell.Currency) != code(buy.Currency) || sell.Multiplier <= 0 || sell.Multiplier != buy.Multiplier:
		return errors.New("both options must have the same currency and contract size")
	case len(sell.Expiry) != 8 || len(buy.Expiry) != 8 || buy.Expiry <= sell.Expiry:
		return errors.New("the option bought must expire later than the one sold")
	}
	return nil
}

// ValidateDraft holds a reviewed draft to the shape of a roll: the
// combination bought at a net price above zero, one leg sold out of a long
// position that covers it, the other bought beside no short position.
func ValidateDraft(draft rpc.OrderDraft) error {
	if draft.Roll == nil {
		return errors.New("the order names no two options")
	}
	c, sell, buy, qty := draft.Contract, draft.Roll.Sell, draft.Roll.Buy, float64(draft.Quantity)
	leg := func(l rpc.StrategyOrderLeg, action string, ratio int) bool {
		return l.Action == action && l.Ratio == ratio && l.Quantity == draft.Quantity && strings.EqualFold(l.Contract.SecType, "OPT") &&
			strings.EqualFold(l.Contract.Exchange, "SMART") && l.Contract.ConID > 0 && l.Contract.Strike > 0 &&
			(l.Contract.Right == "C" || l.Contract.Right == "P") && math.Abs(l.After-l.Before-float64(ratio)*qty) <= 1e-9
	}
	switch {
	case !strings.EqualFold(c.SecType, "BAG") || c.ConID != 0 || c.Expiry != "" || c.Strike != 0 || c.Right != "" || !strings.EqualFold(c.Exchange, "SMART") ||
		code(c.Symbol) != code(sell.Contract.Symbol) || code(c.Currency) != "USD" || code(sell.Contract.Currency) != "USD" || c.Multiplier != sell.Contract.Multiplier:
		return errors.New("it is no combination of two US options on one underlying")
	case draft.Action != rpc.OrderActionBuy || draft.Quantity <= 0 || !positiveFinite(draft.LimitPrice):
		return errors.New("it is not bought at a net price above zero")
	case draft.StrategyGroup != nil || draft.BuyBack != nil || draft.Add != nil:
		return errors.New("it is also another kind of order")
	case !leg(sell, rpc.OrderActionSell, -1) || !leg(buy, rpc.OrderActionBuy, 1) || sell.Contract.ConID == buy.Contract.ConID:
		return errors.New("it does not sell one contract for each it buys")
	}
	if err := ContractsRefusal(sell.Contract, buy.Contract); err != nil {
		return err
	}
	switch {
	case !(sell.Before >= qty-1e-9):
		return fmt.Errorf("it sells %d contracts and the book holds %g of them long", draft.Quantity, max(0, sell.Before))
	case !(buy.Before >= 0):
		return errors.New("the option bought is held short, so buying it would close that line")
	}
	return nil
}

// Impact is a roll's position effect: its own value, so that no gate
// reads the sale of the held leg as a close or a reduction. Before and After
// are the contract sold.
func Impact(roll rpc.OptionRoll) rpc.OrderPositionImpact {
	return rpc.OrderPositionImpact{Before: roll.Sell.Before, After: roll.Sell.After, Effect: rpc.OrderPositionEffectRoll}
}

// DraftLegs are the contracts a combination draft trades, of a strategy
// order or a roll; nil for an order on one contract.
func DraftLegs(draft rpc.OrderDraft) []rpc.StrategyOrderLeg {
	switch {
	case draft.Roll != nil:
		return draft.Roll.Legs()
	case draft.StrategyGroup != nil:
		return draft.StrategyGroup.Legs
	}
	return nil
}

// PermissionContract is the contract whose trading permission an order
// needs: a roll's is the option it opens, never the combination, which has no
// permission class of its own.
func PermissionContract(draft rpc.OrderDraft) rpc.ContractParams {
	if draft.Roll != nil {
		return draft.Roll.Buy.Contract
	}
	return draft.Contract
}

// SellsHeld reports the legs of a roll: one held long option sold, one
// of a later expiry bought beside no short position, one for one. The sold
// contract is held and its premium already counted, so the net limit is all
// the order adds.
func SellsHeld(legs map[int]rpc.StrategyOrderLeg) bool {
	var sell, buy rpc.StrategyOrderLeg
	for _, leg := range legs {
		if leg.Ratio == -1 {
			sell = leg
		}
		if leg.Ratio == 1 {
			buy = leg
		}
	}
	return len(legs) == 2 && sell.Action == rpc.OrderActionSell && buy.Action == rpc.OrderActionBuy && sell.Quantity == buy.Quantity &&
		sell.Before >= float64(sell.Quantity) && buy.Before >= 0 && ContractsRefusal(sell.Contract, buy.Contract) == nil
}

func code(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func positiveFinite(v float64) bool { return v > 0 && !math.IsInf(v, 0) }
