// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// SubmitStockEntryStopForSessionGuarded sends exactly one held stock buy and
// its releasing fixed sell stop under one first-byte guard. Success means written,
// never broker acceptance or protection. There is no retry after uncertainty.
func (c *Connector) SubmitStockEntryStopForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.submitStockEntryStop(ctx, binding, nil, "BUY", contract, entry, childID, childRef, stop, guard)
}

// SubmitShortStockEntryStopForSessionGuarded is
// [Connector.SubmitStockEntryStopForSessionGuarded] for a sale that opens a
// short: a limit SELL for the day and its attached fixed BUY stop, above the
// limit. It does not check that the account is flat, that shares can be
// borrowed or what they cost; the caller does. The broker may answer 404 and
// status Inactive with WhyHeld "locate", which holds the entry while shares
// are located: it is still open and can fill until it is cancelled.
//
// IBKR activates the stop only once the entry has filled completely, so a
// partly filled short has no working stop.
func (c *Connector) SubmitShortStockEntryStopForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.submitStockEntryStop(ctx, binding, nil, "SELL", contract, entry, childID, childRef, stop, guard)
}

// SubmitPaperShortStockEntryStopForSessionGuarded is
// [Connector.SubmitPaperStockEntryStopForSessionGuarded] for a short entry and
// its stop.
func (c *Connector) SubmitPaperShortStockEntryStopForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	return c.submitStockEntryStop(ctx, binding, &gate, "SELL", contract, entry, childID, childRef, stop, guard)
}

// SubmitPaperStockEntryStopForSessionGuarded sends the entry and its stop as
// one group, only on a login whose accounts the broker lists as paper; see
// [PaperOrderGate] for what is checked. The entry must name the gate's account
// and client ID itself.
func (c *Connector) SubmitPaperStockEntryStopForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	return c.submitStockEntryStop(ctx, binding, &gate, "BUY", contract, entry, childID, childRef, stop, guard)
}

// submitStockEntryStop sends the entry, on the side the caller's method
// names, and its stop on the other side as one frame group. Every
// refusal before the first byte is definitely unsent and leaves no order ID,
// reference or tracked order behind.
func (c *Connector) submitStockEntryStop(ctx context.Context, binding ConnectorSessionBinding, gate *PaperOrderGate, side string, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64, guard func() error) error {
	if c == nil || ctx == nil || contract == nil || entry == nil {
		return definitelyUnsent(fmt.Errorf("stock entry and stop require an exact session, contract and entry"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("stock entry session changed"))
	}
	if down, _ := c.backendConnectivityDown(); down {
		return definitelyUnsent(fmt.Errorf("broker backend connectivity unavailable"))
	}
	if !validStockEntryStopTerms(side, contract, entry, childID, childRef, stop) {
		return definitelyUnsent(fmt.Errorf("invalid stock entry and attached stop terms"))
	}
	conn := binding.connection
	if gate != nil && (entry.Account != gate.Account || entry.ClientID != gate.ClientID) {
		return definitelyUnsent(fmt.Errorf("stock entry does not match paper gate"))
	}
	if conn.serverVersion < minServerVerProtoBufPlaceOrder {
		return definitelyUnsent(fmt.Errorf("attached stock stop requires current broker protocol"))
	}
	parent := rawIBKROrder(contract, entry)
	parent.Transmit = false
	parent.WhatIf = false
	exit := "SELL"
	if side == "SELL" {
		exit = "BUY"
	}
	child := rawIBKROrder(contract, &RawOrder{OrderID: childID, ClientID: entry.ClientID, Account: entry.Account, OrderRef: childRef, Action: exit, TotalQty: entry.TotalQty, OrderType: "STP", AuxPrice: stop, TIF: "GTC", TriggerMethod: 2, OpenClose: "C"})
	child.ParentID = entry.OrderID
	child.Transmit = true
	orders := []*IBKROrder{parent, child}
	// Fully validate and encode both legs before claiming either for dispatch.
	if gate != nil {
		if err := gate.validateSession(conn, binding.epoch); err != nil {
			return definitelyUnsent(err)
		}
		guard = gate.wireGuard(conn, binding.epoch, guard)
	}
	frames, err := encodeStockEntryStop(orders)
	if err != nil {
		return definitelyUnsent(err)
	}
	c.brokerIDNamespaceMu.Lock()
	if err := c.claimStockEntryStopIDsLocked(conn, binding.epoch, orders); err != nil {
		c.brokerIDNamespaceMu.Unlock()
		return definitelyUnsent(err)
	}
	defer func() {
		for _, o := range orders {
			conn.discardOrderIDReservation(o.OrderID)
		}
	}()
	err = c.trackStockEntryStop(orders)
	c.brokerIDNamespaceMu.Unlock()
	if err != nil {
		return definitelyUnsent(err)
	}
	err = conn.sendBoundFrames(ctx, frames[0], RequestTypeOrder, binding.epoch, true, guard, 0, frames[1:])
	c.settleStockEntryStop(orders, err)
	// Never claim Submitted from a socket write; exact callbacks own lifecycle.
	return err
}

// validStockEntryStopTerms admits only a plain regular-session limit order of
// a stock for the day on the given side, with a stop on the losing side of
// its limit (below a buy, above a sale), and distinct IDs and references for
// the two orders.
func validStockEntryStopTerms(side string, contract *Contract, entry *RawOrder, childID int, childRef string, stop float64) bool {
	plainEntry := contract.ConID > 0 && contract.SecType == "STK" && len(contract.ComboLegs) == 0 &&
		entry.Action == side && entry.OrderType == "LMT" && entry.TIF == "DAY" && entry.TotalQty >= 1 && entry.TotalQty <= 1000000 &&
		entry.Changes == nil && entry.OcaGroup == "" && entry.OcaType == 0 && !entry.OutsideRth && entry.Account != ""
	distinct := entry.OrderID > 0 && childID > entry.OrderID &&
		strings.TrimSpace(entry.OrderRef) != "" && strings.TrimSpace(childRef) != "" && childRef != entry.OrderRef
	losing := side == "BUY" && stop < entry.LmtPrice || side == "SELL" && stop > entry.LmtPrice
	return plainEntry && distinct && isPositiveFiniteStockPrice(entry.LmtPrice) && isPositiveFiniteStockPrice(stop) && losing
}

// encodeStockEntryStop validates each order and its text, and returns the frame
// for each.
func encodeStockEntryStop(orders []*IBKROrder) ([][]byte, error) {
	frames := make([][]byte, len(orders))
	for i, o := range orders {
		if err := ValidateOrder(o); err != nil {
			return nil, err
		}
		for _, v := range []string{o.Account, o.OrderRef, o.Symbol, o.Exchange, o.Currency, o.LocalSymbol, o.TradingClass, o.PrimaryExch} {
			if err := ensureASCII("stock entry/stop identity", v); err != nil {
				return nil, err
			}
		}
		var err error
		frames[i], err = encodePlaceOrderProtoFrame(o)
		if err != nil {
			return nil, err
		}
	}
	return frames, nil
}

// claimStockEntryStopIDsLocked reserves the order ID of each order in the
// session's epoch, or none of them. The caller holds brokerIDNamespaceMu.
func (c *Connector) claimStockEntryStopIDsLocked(conn *Connection, epoch uint64, orders []*IBKROrder) error {
	for _, o := range orders {
		if c.feeRequestOwnsID(o.OrderID) || c.PlacedOrderID(o.OrderID) {
			return fmt.Errorf("attached order ID already in use")
		}
	}
	for _, o := range orders {
		_, fresh, err := conn.claimOrderIDForForwardingAtEpochFresh(o.OrderID, false, &epoch, nil)
		if err != nil || !fresh {
			for _, p := range orders {
				conn.discardOrderIDReservation(p.OrderID)
			}
			if err == nil {
				err = fmt.Errorf("attached order ID must be newly reserved")
			}
			return err
		}
		c.orderIDHighWater = max(c.orderIDHighWater, o.OrderID)
	}
	return nil
}

// trackStockEntryStop adds both orders to the open orders as pending, or
// neither.
func (c *Connector) trackStockEntryStop(orders []*IBKROrder) error {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	// References are reserved by the durable pair journal. Refuse aliasing rather
	// than overwriting a pending entry belonging to another operation.
	for _, o := range orders {
		_, refExists := c.openOrders[o.OrderRef]
		_, idExists := c.brokerOrderIndex[strconv.Itoa(o.OrderID)]
		if refExists || idExists {
			return fmt.Errorf("attached order reference already in use")
		}
	}
	for _, o := range orders {
		id := strconv.Itoa(o.OrderID)
		now := time.Now()
		c.openOrders[o.OrderRef] = &trackedOrder{ID: o.OrderRef, BrokerID: id, Symbol: o.Symbol, Side: OrderSide(o.Action), Quantity: float64(o.TotalQty), OrderType: mapIBOrderType(o.OrderType), LimitPrice: o.LmtPrice, StopPrice: o.AuxPrice, TimeInForce: mapIBTimeInForce(o.TIF), Status: OrderStatusPending, CreatedAt: now, UpdatedAt: now}
		c.brokerOrderIndex[id] = o.OrderRef
	}
	return nil
}

// settleStockEntryStop drops both orders when nothing was sent. Otherwise, an
// uncertain send included, their IDs count as placed.
func (c *Connector) settleStockEntryStop(orders []*IBKROrder, sendErr error) {
	c.orderMu.Lock()
	defer c.orderMu.Unlock()
	if sendErr != nil && SendDispositionOf(sendErr) == SendDispositionDefinitelyUnsent {
		for _, o := range orders {
			delete(c.openOrders, o.OrderRef)
			delete(c.brokerOrderIndex, strconv.Itoa(o.OrderID))
		}
		return
	}
	if c.placedOrderIDs == nil {
		c.placedOrderIDs = make(map[int]struct{})
	}
	for _, o := range orders {
		c.placedOrderIDs[o.OrderID] = struct{}{}
	}
}

func isPositiveFiniteStockPrice(p float64) bool { return p > 0 && !math.IsNaN(p) && !math.IsInf(p, 0) }
