// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrStageOrderRefused marks an order the stage-only sender will not send.
// Nothing was written to the broker.
var ErrStageOrderRefused = errors.New("order staging refused")

// Order.proto field numbers the stage sender inspects on the finished frame
// (IBKR's own definition: whatIf = 65, transmit = 66).
const (
	protoPlaceOrderOrderField = 3
	protoOrderWhatIfField     = 65
	protoOrderTransmitField   = 66
)

// StageOrderForSessionGuarded sends one order to TWS without the transmit
// flag: TWS holds it as an untransmitted line and nothing reaches the market
// until a person transmits it there. It is available in every build and is
// the only order-writing method the standard build can use on a live account.
//
// It is deliberately not a switch on the placing path. It builds its own
// frame, refuses every shape but a plain limit day order for a stock, an ETF
// or one exactly named option contract, and reads the
// finished frame back: a frame that carries transmit or whatIf is never
// written. The order ID is always freshly allocated; an explicit ID (a change
// to an existing order) is refused. A nil error means the frame was written,
// not that TWS shows the order. Owner instruction, 2026-12-15 08:24 CET
// (stage in TWS, a person transmits there); held-ness observed on a paper
// account at server version 203 the same day.
func (c *Connector) StageOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, order *RawOrder, guard func() error) error {
	if c == nil {
		return definitelyUnsent(fmt.Errorf("broker Connector is nil"))
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker order context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if contract == nil {
		return definitelyUnsent(fmt.Errorf("broker order contract is nil"))
	}
	if order == nil {
		return definitelyUnsent(fmt.Errorf("broker order is nil"))
	}
	if err := validateStageOrderShape(contract, order); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	if down, at := c.backendConnectivityDown(); down {
		return definitelyUnsent(fmt.Errorf("TWS reported IBKR backend connectivity lost at %s (code 1100) with no restore notice yet; refusing to stage a broker order into a dead link", at.Format(time.RFC3339)))
	}
	conn := binding.connection

	ibkrOrder := rawIBKROrder(contract, order)
	ibkrOrder.Transmit, ibkrOrder.WhatIf = false, false

	c.brokerIDNamespaceMu.Lock()
	id, claimEpoch, err := c.nextDisjointOrderIDLockedForSession(binding)
	if err != nil {
		c.brokerIDNamespaceMu.Unlock()
		return definitelyUnsent(err)
	}
	ibkrOrder.OrderID = id
	c.orderIDHighWater = max(c.orderIDHighWater, id)
	c.brokerIDNamespaceMu.Unlock()
	defer conn.discardOrderIDReservation(id)

	// The caller's guard runs just before the write and can read the ID
	// there, to record it before the broker can answer. The ID is kept as
	// staged, so a broker error for it is delivered, and deliberately not as
	// placed: a placed ID may be changed without the broker's report of the
	// order, and a second placeOrder on a staged ID is what would transmit
	// the held line.
	order.OrderID = id
	c.orderMu.Lock()
	if c.stagedOrderIDs == nil {
		c.stagedOrderIDs = make(map[int]struct{})
	}
	c.stagedOrderIDs[id] = struct{}{}
	c.orderMu.Unlock()

	err = conn.stageOrderForEpochGuarded(ctx, ibkrOrder, claimEpoch, guard)
	if err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent {
		order.ClientID = ibkrOrder.ClientID
	} else {
		order.OrderID = 0
		c.orderMu.Lock()
		delete(c.stagedOrderIDs, id)
		c.orderMu.Unlock()
	}
	if err != nil {
		return fmt.Errorf("failed to stage order: %w", err)
	}
	what := contract.Symbol
	if strings.EqualFold(contract.SecType, "OPT") {
		what = fmt.Sprintf("%s %s %g %s (conId %d)", contract.Symbol, contract.Expiry, contract.Strike, strings.ToUpper(contract.Right), contract.ConID)
	}
	c.logInfo("Order staged untransmitted: ID=%d, %s %s %d @ %.2f (TIF=%s)",
		ibkrOrder.OrderID, order.Action, what, order.TotalQty, order.LmtPrice, order.TIF)
	return nil
}

// validateStageOrderShape admits the two shapes staging supports: a stock or
// ETF, or one exactly named option contract (owner instruction 2026-12-15
// 20:51 CET, "Single-leg now"), bought or sold at a limit, for the day,
// standing alone. A combination, a roll and every other contract type stay
// refused.
func validateStageOrderShape(contract *Contract, order *RawOrder) error {
	refuse := func(what string) error {
		return fmt.Errorf("%w: %s", ErrStageOrderRefused, what)
	}
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK":
	case "OPT":
		right := strings.ToUpper(strings.TrimSpace(contract.Right))
		if contract.ConID <= 0 || len(strings.TrimSpace(contract.Expiry)) != 8 || !(contract.Strike > 0) || (right != "C" && right != "P") || contract.Multiplier <= 0 {
			return refuse("a staged option names one exact contract: its contract ID, expiry, strike, right and multiplier")
		}
	default:
		return refuse("only a stock, an ETF or one option contract can be staged")
	}
	if len(contract.ComboLegs) > 0 {
		return refuse("a combination cannot be staged")
	}
	switch strings.ToUpper(strings.TrimSpace(order.Action)) {
	case "BUY", "SELL":
	default:
		return refuse("the action must be BUY or SELL")
	}
	if !strings.EqualFold(strings.TrimSpace(order.OrderType), "LMT") {
		return refuse("only limit orders can be staged")
	}
	if order.LmtPrice <= 0 {
		return refuse("a staged order needs a positive limit price")
	}
	if !strings.EqualFold(strings.TrimSpace(order.TIF), "DAY") {
		return refuse("only day orders can be staged")
	}
	if order.TotalQty <= 0 {
		return refuse("a staged order needs a positive whole quantity")
	}
	if order.OrderID != 0 || order.PermID != 0 || order.Changes != nil {
		return refuse("staging never changes an existing order")
	}
	if order.ParentID != 0 || strings.TrimSpace(order.OcaGroup) != "" || order.OcaType != 0 {
		return refuse("a staged order stands alone, with no parent or linked group")
	}
	if order.AuxPrice != 0 || order.TrailStopPrice != 0 || order.TrailingPercent != 0 || order.LmtPriceOffset != 0 ||
		order.TriggerMethod != 0 || strings.TrimSpace(order.AdaptivePriority) != "" || order.OutsideRth {
		return refuse("stops, trails, Adaptive and outside-hours orders cannot be staged")
	}
	return nil
}

func (c *Connection) stageOrderForEpochGuarded(ctx context.Context, order *IBKROrder, epoch uint64, guard func() error) error {
	if order == nil {
		return definitelyUnsent(fmt.Errorf("order is nil"))
	}
	if !c.IsConnected() {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	// Held-ness is proven only for the protobuf placeOrder frame.
	if c.serverVersion < minServerVerProtoBufPlaceOrder {
		return definitelyUnsent(fmt.Errorf("%w: server version %d is too old to stage an order; upgrade TWS", ErrStageOrderRefused, c.serverVersion))
	}
	claimed, err := preparePlaceOrder(order, c, &epoch)
	if err != nil {
		return definitelyUnsent(err)
	}
	order.Transmit, order.WhatIf = false, false
	c.clearWhatIfOrderID(order.OrderID)
	frame, err := encodeStageOrderProtoFrame(order)
	if err != nil {
		return definitelyUnsent(err)
	}
	return c.sendMessageWithTypeContextForEpochGuarded(ctx, frame, RequestTypeOrder, claimed, true, guard)
}

// encodeStageOrderProtoFrame encodes a held placeOrder frame and proves on
// the encoded bytes that it carries neither transmit nor whatIf.
func encodeStageOrderProtoFrame(order *IBKROrder) ([]byte, error) {
	if order.Transmit || order.WhatIf {
		return nil, fmt.Errorf("%w: the order asks to transmit", ErrStageOrderRefused)
	}
	frame, err := encodePlaceOrderProtoFrame(order)
	if err != nil {
		return nil, err
	}
	if err := requireHeldPlaceOrderFrame(frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// requireHeldPlaceOrderFrame reads a finished placeOrder frame and refuses it
// unless its order message is present exactly once and holds no transmit and
// no whatIf field, set or unset.
func requireHeldPlaceOrderFrame(frame []byte) error {
	if len(frame) < 4 || int(binary.BigEndian.Uint32(frame[:4])) != protoPlaceOrderMsgID {
		return fmt.Errorf("%w: not a placeOrder frame", ErrStageOrderRefused)
	}
	orders := 0
	err := forEachProtoField(frame[4:], func(fieldNumber, wireType int, value []byte) error {
		if fieldNumber != protoPlaceOrderOrderField {
			return nil
		}
		if wireType != protoWireBytes {
			return fmt.Errorf("%w: malformed order message", ErrStageOrderRefused)
		}
		orders++
		return forEachProtoField(value, func(orderField, _ int, _ []byte) error {
			switch orderField {
			case protoOrderTransmitField:
				return fmt.Errorf("%w: the frame carries the transmit field", ErrStageOrderRefused)
			case protoOrderWhatIfField:
				return fmt.Errorf("%w: the frame carries the whatIf field", ErrStageOrderRefused)
			}
			return nil
		})
	})
	if err != nil {
		if errors.Is(err, ErrStageOrderRefused) {
			return err
		}
		return fmt.Errorf("%w: unreadable frame: %w", ErrStageOrderRefused, err)
	}
	if orders != 1 {
		return fmt.Errorf("%w: the frame holds %d order messages", ErrStageOrderRefused, orders)
	}
	return nil
}

// RaiseOrderIDFloor keeps every order ID this Connector hands out above
// floor: the highest ID a staged order of an earlier session may still hold
// in TWS.
func (c *Connector) RaiseOrderIDFloor(floor int) {
	if c == nil {
		return
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	conn.raiseOrderIDFloor(floor)
}
