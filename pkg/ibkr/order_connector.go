// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RawOrder contains the broker-wire fields accepted by Connector order-write
// methods. Numeric price fields use the contract currency. Callers are
// responsible for supplying a broker-valid combination of order type, prices,
// quantity, time in force, account, and routing fields.
type RawOrder struct {
	ParentID int
	// AdaptivePriority requests IBKR Adaptive, never a plain-limit fallback.
	AdaptivePriority string
	OrderID          int
	ClientID         int
	PermID           int
	Action           string // BUY or SELL
	TotalQty         int
	OrderType        string // MKT, LMT, STP, etc.
	LmtPrice         float64
	LmtPriceSet      bool
	AuxPrice         float64 // Stop price for stop orders
	TrailStopPrice   float64
	TrailingPercent  float64
	LmtPriceOffset   float64
	TIF              string // Time in force: DAY, GTC, IOC, etc.
	TriggerMethod    int    // IBKR stop trigger method for stop/trailing orders
	Account          string
	OrderRef         string // Our internal order ID
	OutsideRth       bool   // Allow execution outside regular trading hours
	OpenClose        string // O=open, C=close
	// OcaGroup and OcaType place the order in an IBKR one-cancels-all
	// group (Order.proto ocaGroup=27, ocaType=30). OcaType is 1 (cancel the
	// others with block), 2 (reduce the others with block) or 3 (reduce
	// without block); a group needs a type and a type needs a group.
	OcaGroup string
	OcaType  int
	// Changes names the open order an explicit-ID send changes (its
	// permanent ID, account and reference); never sent on the wire. An ID
	// this process did not place is claimed below the session's order-ID
	// frontier only when the broker reported it on the bound socket
	// generation under this identity.
	Changes *OrderChangeIdentity
}

// SubmitOrder sends an unrestricted order through the active broker
// connection. Default builds return [ErrTradingDisabled] before transmission;
// builds with the "trading" tag enable the wire path. A successful return means
// the frame was sent, not that the broker accepted or filled the order.
func (c *Connector) SubmitOrder(contract *Contract, order *RawOrder) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.SubmitOrderForSession(binding, contract, order)
}

// SubmitOrderForSession sends an unrestricted order only on the exact
// Connector socket generation named by binding. The binding must have been
// captured from this Connector; reconnect or disconnect drift is rejected at
// allocator claim and again at the transport boundary before any wire write.
func (c *Connector) SubmitOrderForSession(binding ConnectorSessionBinding, contract *Contract, order *RawOrder) error {
	return c.SubmitOrderForSessionGuarded(context.Background(), binding, contract, order, nil)
}

// SubmitOrderForSessionGuarded carries caller cancellation and a final
// authority guard to the exact socket write. guard runs under the connection
// transport lock after pacing and epoch checks, immediately before any byte.
func (c *Connector) SubmitOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, order *RawOrder, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.submitOrderForSession(ctx, binding, contract, order, nil, guard)
}

// SubmitPaperOrder sends an order for gate's account, only on a login whose
// accounts the broker lists as paper; see [PaperOrderGate] for what is checked.
// An empty order.Account is sent as the gate's, and another account is
// refused. It is available in default builds without enabling
// [Connector.SubmitOrder]. A successful return means the frame was sent, not
// that the broker accepted or filled the order.
func (c *Connector) SubmitPaperOrder(gate PaperOrderGate, contract *Contract, order *RawOrder) error {
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.SubmitPaperOrderForSession(binding, gate, contract, order)
}

// SubmitPaperOrderForSession is [Connector.SubmitPaperOrder] on the exact
// Connector socket generation named by binding, whose own account list must
// prove the paper login.
func (c *Connector) SubmitPaperOrderForSession(binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, order *RawOrder) error {
	return c.SubmitPaperOrderForSessionGuarded(context.Background(), binding, gate, contract, order, nil)
}

// SubmitPaperOrderForSessionGuarded is the paper-gated counterpart to
// SubmitOrderForSessionGuarded. The account list is checked again under the
// transport lock, just before guard runs.
func (c *Connector) SubmitPaperOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, contract *Contract, order *RawOrder, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	return c.submitOrderForSession(ctx, binding, contract, order, &gate, guard)
}

func (c *Connector) submitOrderForSession(ctx context.Context, binding ConnectorSessionBinding, contract *Contract, order *RawOrder, paperGate *PaperOrderGate, guard func() error) error {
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
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	if down, at := c.backendConnectivityDown(); down {
		return definitelyUnsent(fmt.Errorf("TWS reported IBKR backend connectivity lost at %s (code 1100) with no restore notice yet; refusing to transmit a broker order into a dead link", at.Format(time.RFC3339)))
	}
	conn := binding.connection

	ibkrOrder := rawIBKROrder(contract, order)

	// Bind the order id under the same coordination boundary used by the exact
	// historical request. Read-only requests keep their IDs; a colliding or
	// stale caller-supplied order is refused before local indexing or wire send.
	var claimEpoch uint64
	newOrder := true
	c.brokerIDNamespaceMu.Lock()
	if ibkrOrder.OrderID <= 0 {
		var err error
		ibkrOrder.OrderID, claimEpoch, err = c.nextDisjointOrderIDLockedForSession(binding)
		if err != nil {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(err)
		}
	} else {
		if c.feeRequestOwnsID(ibkrOrder.OrderID) {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(fmt.Errorf("%w: explicit order ID is owned by an active read-only request", ErrBrokerIDNamespaceConflict))
		}
		// Only an order this process placed is owned here: an ID it merely
		// changed (an earlier process's or another app's order) proves its
		// identity on every change (OrderChangeIdentity).
		owned := c.PlacedOrderID(ibkrOrder.OrderID)
		guard = conn.orderChangeWireGuard(ibkrOrder.OrderID, binding.epoch, order.Changes, owned, guard)
		var err error
		claimEpoch, newOrder, err = conn.claimOrderIDForForwardingAtEpochFresh(ibkrOrder.OrderID, owned, &binding.epoch, order.Changes)
		if err != nil {
			c.brokerIDNamespaceMu.Unlock()
			return definitelyUnsent(err)
		}
	}
	defer conn.discardOrderIDReservation(ibkrOrder.OrderID)
	c.orderIDHighWater = max(c.orderIDHighWater, ibkrOrder.OrderID)

	brokerID := strconv.Itoa(ibkrOrder.OrderID)
	localID := strings.TrimSpace(order.OrderRef)
	if localID == "" {
		localID = brokerID
	}
	now := time.Now()
	stopPrice := order.AuxPrice
	if order.TrailStopPrice != 0 {
		stopPrice = order.TrailStopPrice
	}
	coreOrder := &trackedOrder{
		ID:              localID,
		BrokerID:        brokerID,
		Symbol:          contract.Symbol,
		Side:            OrderSide(order.Action),
		Quantity:        float64(order.TotalQty),
		OrderType:       mapIBOrderType(order.OrderType),
		LimitPrice:      order.LmtPrice,
		StopPrice:       stopPrice,
		TimeInForce:     mapIBTimeInForce(order.TIF),
		Status:          OrderStatusPending,
		CreatedAt:       now,
		UpdatedAt:       now,
		AllowOutsideRth: order.OutsideRth,
	}

	c.orderMu.Lock()
	previousOrder, hadPreviousOrder := c.openOrders[localID]
	previousIndex, hadPreviousIndex := c.brokerOrderIndex[brokerID]
	c.openOrders[localID] = coreOrder
	c.brokerOrderIndex[brokerID] = localID
	c.orderMu.Unlock()
	c.brokerIDNamespaceMu.Unlock()

	// Place the order through the connection after local indexing so fast
	// broker callbacks and errors can be correlated with the journal.
	var err error
	if paperGate != nil {
		err = conn.placePaperOrderForEpochGuarded(ctx, *paperGate, ibkrOrder, claimEpoch, guard)
	} else {
		err = conn.placeOrderForEpochGuarded(ctx, ibkrOrder, claimEpoch, guard)
	}
	// Indexing a queued instruction is not placement authority. Retain it
	// only after a successful or uncertain write, never a definite non-send.
	if newOrder && (err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent) {
		c.orderMu.Lock()
		if c.placedOrderIDs == nil {
			c.placedOrderIDs = make(map[int]struct{})
		}
		c.placedOrderIDs[ibkrOrder.OrderID] = struct{}{}
		c.orderMu.Unlock()
	}
	if err != nil {
		if SendDispositionOf(err) == SendDispositionDefinitelyUnsent {
			c.orderMu.Lock()
			if hadPreviousOrder {
				c.openOrders[localID] = previousOrder
			} else {
				delete(c.openOrders, localID)
			}
			if hadPreviousIndex {
				c.brokerOrderIndex[brokerID] = previousIndex
			} else {
				delete(c.brokerOrderIndex, brokerID)
			}
			c.orderMu.Unlock()
		}
		// A possibly written instruction retains its exact positive ID and local
		// correlation so callbacks and a later safety cancel can still find it.
		order.OrderID = ibkrOrder.OrderID
		order.ClientID = ibkrOrder.ClientID
		order.PermID = ibkrOrder.PermID
		return fmt.Errorf("failed to place order: %w", err)
	}
	order.OrderID = ibkrOrder.OrderID
	order.ClientID = ibkrOrder.ClientID
	order.PermID = ibkrOrder.PermID

	if newBrokerID := strconv.Itoa(ibkrOrder.OrderID); newBrokerID != brokerID {
		c.orderMu.Lock()
		delete(c.brokerOrderIndex, brokerID)
		coreOrder.BrokerID = newBrokerID
		c.brokerOrderIndex[newBrokerID] = localID
		c.orderMu.Unlock()
	}

	c.logInfo("Order submitted: ID=%d, %s %s %d @ %.2f (TIF=%s, OutsideRth=%v)",
		ibkrOrder.OrderID, order.Action, contract.Symbol, order.TotalQty,
		order.LmtPrice, order.TIF, order.OutsideRth)

	return nil
}

func rawIBKROrder(contract *Contract, order *RawOrder) *IBKROrder {
	ibkrOrder := &IBKROrder{
		ParentID:         order.ParentID,
		AdaptivePriority: order.AdaptivePriority,
		OrderID:          order.OrderID,
		ClientID:         order.ClientID,
		PermID:           order.PermID,
		ConID:            contract.ConID,
		Symbol:           contract.Symbol,
		SecType:          contract.SecType,
		Expiry:           contract.Expiry,
		Strike:           contract.Strike,
		Right:            contract.Right,
		Multiplier:       multiplierToString(contract.Multiplier),
		Exchange:         contract.Exchange,
		PrimaryExch:      contract.PrimaryExch,
		Currency:         contract.Currency,
		LocalSymbol:      contract.LocalSymbol,
		TradingClass:     contract.TradingClass,
		SecIDType:        contract.SecIDType,
		SecID:            contract.SecID,
		ComboLegs:        append([]ComboLeg(nil), contract.ComboLegs...),
		BondRules:        cloneBondOrderRules(contract.BondRules),
		Action:           order.Action,
		TotalQty:         order.TotalQty,
		OrderType:        order.OrderType,
		LmtPrice:         order.LmtPrice,
		LmtPriceSet:      order.LmtPriceSet || strings.EqualFold(order.OrderType, "LMT"),
		AuxPrice:         order.AuxPrice,
		TrailStopPrice:   order.TrailStopPrice,
		TrailingPercent:  order.TrailingPercent,
		LmtPriceOffset:   order.LmtPriceOffset,
		TIF:              order.TIF,
		TriggerMethod:    order.TriggerMethod,
		OrderRef:         order.OrderRef,
		OutsideRth:       order.OutsideRth,
		OcaGroup:         strings.TrimSpace(order.OcaGroup),
		OcaType:          order.OcaType,
		Account:          order.Account,
		Transmit:         true,
		OpenClose:        strings.ToUpper(strings.TrimSpace(order.OpenClose)),
		Origin:           0,
	}
	if ibkrOrder.OpenClose == "" {
		ibkrOrder.OpenClose = "O"
	}

	return ibkrOrder
}

// ReserveOrderID claims the next broker order ID without submitting an order.
// Default builds return [ErrTradingDisabled]. The ID is consumed locally and
// should be passed to a later [Connector.SubmitOrder] call.
func (c *Connector) ReserveOrderID() (int, error) {
	if !tradingEnabled {
		return 0, ErrTradingDisabled
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return 0, fmt.Errorf("not connected to IBKR")
	}
	return c.ReserveOrderIDForSession(binding)
}

// ReserveOrderIDForSession claims the next broker order ID from the exact
// socket generation named by binding. The reservation remains tied to that
// epoch and cannot authorize a later-session submission.
func (c *Connector) ReserveOrderIDForSession(binding ConnectorSessionBinding) (int, error) {
	if !tradingEnabled {
		return 0, ErrTradingDisabled
	}
	if !c.SessionCurrent(binding) {
		return 0, fmt.Errorf("broker session binding is not current for this Connector")
	}
	c.brokerIDNamespaceMu.Lock()
	id, _, err := c.nextDisjointOrderIDLockedForSession(binding)
	if err != nil {
		c.brokerIDNamespaceMu.Unlock()
		return 0, err
	}
	c.orderIDHighWater = max(c.orderIDHighWater, id)
	c.brokerIDNamespaceMu.Unlock()
	return id, nil
}

func (c *Connector) nextDisjointOrderIDLockedForSession(binding ConnectorSessionBinding) (int, uint64, error) {
	for {
		id, epoch, err := binding.connection.reserveNextOrderIDForEpoch(binding.epoch)
		if err != nil {
			return 0, epoch, err
		}
		if !c.feeRequestOwnsID(id) {
			return id, epoch, nil
		}
		binding.connection.discardOrderIDReservation(id)
	}
}

func (c *Connector) nextDisjointOrderIDLocked(conn *Connection) (int, uint64, error) {
	for {
		id, epoch, err := conn.reserveNextOrderID()
		if err != nil {
			return 0, epoch, err
		}
		if !c.feeRequestOwnsID(id) {
			return id, epoch, nil
		}
		// The shared frontier remains consumed, but a skipped read-owned ID
		// must not retain order-reservation provenance that could authorize a
		// later explicit claim.
		conn.discardOrderIDReservation(id)
	}
}

func (c *Connector) feeRequestOwnsID(id int) bool {
	if id <= 0 {
		return false
	}
	c.historicalMu.Lock()
	defer c.historicalMu.Unlock()
	request := c.historicalReqs[id]
	return c.historicalRouteReqs[id] != nil || (request != nil && request.requestOwnsNoticeCollision)
}

type orderLifecycleHandlerEntry struct {
	legacy  func(OrderLifecycleEvent)
	receipt func(OrderLifecycleReceipt)
}

// RegisterOrderLifecycleHandler appends a compatibility callback for broker
// order lifecycle messages. Callbacks run synchronously in registration order
// and must return quickly. A nil Connector or handler is ignored.
func (c *Connector) RegisterOrderLifecycleHandler(handler func(OrderLifecycleEvent)) {
	if c == nil || handler == nil {
		return
	}
	c.orderLifecycleMu.Lock()
	c.orderLifecycle = append(c.orderLifecycle, orderLifecycleHandlerEntry{legacy: handler})
	c.orderLifecycleMu.Unlock()
}

// RegisterOrderLifecycleReceiptHandler appends a callback that receives the
// exact socket-session receipt for every event.
func (c *Connector) RegisterOrderLifecycleReceiptHandler(handler func(OrderLifecycleReceipt)) {
	if c == nil || handler == nil {
		return
	}
	c.orderLifecycleMu.Lock()
	c.orderLifecycle = append(c.orderLifecycle, orderLifecycleHandlerEntry{receipt: handler})
	c.orderLifecycleMu.Unlock()
}

// OrderLifecycleGeneration returns the current connection-local order-event
// frontier without issuing a broker request. Zero means no accepted lifecycle
// callback has been observed by this Connector.
func (c *Connector) OrderLifecycleGeneration() uint64 {
	if c == nil {
		return 0
	}
	return c.orderLifecycleGeneration.Load()
}

func multiplierToString(mult int) string {
	if mult <= 0 {
		return ""
	}
	return strconv.Itoa(mult)
}

// CancelOrder sends a cancellation for broker orderID. Default builds return
// [ErrTradingDisabled]. A successful return means the cancellation frame was
// sent, not that the broker confirmed the order cancelled.
func (c *Connector) CancelOrder(orderID int) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.CancelOrderForSession(binding, orderID)
}

// CancelOrderForSession sends a cancellation only on the exact Connector
// socket generation named by binding.
func (c *Connector) CancelOrderForSession(binding ConnectorSessionBinding, orderID int) error {
	return c.CancelOrderForSessionGuarded(context.Background(), binding, orderID, nil)
}

// CancelOrderForSessionGuarded carries caller cancellation and a final
// authority guard to the exact cancel frame.
func (c *Connector) CancelOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, orderID int, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	err := binding.connection.cancelOrderForEpochGuarded(ctx, orderID, binding.epoch, guard)
	if err != nil {
		return fmt.Errorf("failed to cancel order: %w", err)
	}

	c.logInfo("Order cancel request sent for ID: %d", orderID)

	return nil
}

// CancelPaperOrder sends a cancellation for broker orderID, only on a login
// whose accounts the broker lists as paper; see [PaperOrderGate] for what is
// checked. A cancel carries no account, so which of the login's paper accounts
// holds the order is not checked. A successful return means the frame was
// sent, not that the broker confirmed cancellation.
func (c *Connector) CancelPaperOrder(gate PaperOrderGate, orderID int) error {
	binding, ok := c.CaptureSession()
	if !ok {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	return c.CancelPaperOrderForSession(binding, gate, orderID)
}

// CancelPaperOrderForSession is [Connector.CancelPaperOrder] on the exact
// Connector socket generation named by binding, whose own account list must
// prove the paper login.
func (c *Connector) CancelPaperOrderForSession(binding ConnectorSessionBinding, gate PaperOrderGate, orderID int) error {
	return c.CancelPaperOrderForSessionGuarded(context.Background(), binding, gate, orderID, nil)
}

// CancelPaperOrderForSessionGuarded is the paper-gated counterpart to
// CancelOrderForSessionGuarded. The account list is checked again under the
// transport lock, just before guard runs.
func (c *Connector) CancelPaperOrderForSessionGuarded(ctx context.Context, binding ConnectorSessionBinding, gate PaperOrderGate, orderID int, guard func() error) error {
	if err := gate.validate(); err != nil {
		return definitelyUnsent(err)
	}
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.SessionCurrent(binding) {
		return definitelyUnsent(fmt.Errorf("broker session binding is not current for this Connector"))
	}
	if err := binding.connection.cancelPaperOrderForEpochGuarded(ctx, gate, orderID, binding.epoch, guard); err != nil {
		return fmt.Errorf("failed to cancel order: %w", err)
	}
	c.logInfo("Paper order cancel request sent for ID: %d", orderID)
	return nil
}

// whyHeldLocate is the hold reason of a short sale waiting for shares to
// borrow (error 404). The broker reports it Inactive, as it does a rejected
// order, but it can still fill or be cancelled, so it stays tracked.
const whyHeldLocate = "locate"

// handleOrderStatus processes order status updates
func (c *Connector) handleOrderStatus(fields []string) {
	if len(fields) < 3 {
		return
	}

	start := 1
	if len(fields) > 3 && isNumeric(fields[1]) && isNumeric(fields[2]) {
		start = 2
	}
	if len(fields) <= start+3 {
		return
	}

	orderID := ""
	status := ""
	filled := "0"
	remaining := "0"
	avgFillPrice := "0"
	lastFillPrice := "0"
	whyHeld := ""
	if len(fields) > 1 && fields[1] == "protobuf" {
		orderID = summaryFieldValue(fields, "orderId=")
		status = summaryFieldValue(fields, "status=")
		filled = summaryFieldValue(fields, "filled=")
		remaining = summaryFieldValue(fields, "remaining=")
		avgFillPrice = summaryFieldValue(fields, "avgFillPrice=")
		lastFillPrice = summaryFieldValue(fields, "lastFillPrice=")
		whyHeld = summaryFieldValue(fields, "whyHeld=")
	} else {
		orderID = fields[start]
		status = fields[start+1]
		filled = fields[start+2]
		remaining = fields[start+3]
		if len(fields) > start+4 {
			avgFillPrice = fields[start+4]
		}
		// EDecoder: permId, parentId, lastFillPrice, clientId, whyHeld.
		if len(fields) > start+7 {
			lastFillPrice = fields[start+7]
		}
		if len(fields) > start+9 {
			whyHeld = fields[start+9]
		}
	}
	if orderID == "" || status == "" {
		return
	}

	filledQty, _ := strconv.ParseFloat(filled, 64)
	remainingQty, _ := strconv.ParseFloat(remaining, 64)
	avgPx, _ := strconv.ParseFloat(avgFillPrice, 64)
	lastPx, _ := strconv.ParseFloat(lastFillPrice, 64)

	c.logOrderStatus(orderID, status, filledQty, remainingQty, avgPx)

	c.orderMu.Lock()
	internalID, ok := c.brokerOrderIndex[orderID]
	if !ok {
		// Fallback: try direct lookup using broker ID as key (some tests store that way)
		internalID = orderID
	}
	order, exists := c.openOrders[internalID]
	if !exists {
		c.orderMu.Unlock()
		return
	}

	order.BrokerID = orderID
	order.FilledQty = filledQty
	if avgPx > 0 {
		order.FilledPrice = avgPx
	} else if lastPx > 0 {
		order.FilledPrice = lastPx
	}
	order.UpdatedAt = time.Now()
	order.Status = mapIBOrderStatus(status, filledQty, remainingQty)
	if strings.EqualFold(status, "Inactive") && strings.EqualFold(strings.TrimSpace(whyHeld), whyHeldLocate) {
		order.Status = OrderStatusPending
	}
	if whyHeld != "" {
		order.Reason = whyHeld
	}

	if order.Status == OrderStatusFilled && order.FilledAt == nil {
		now := time.Now()
		order.FilledAt = &now
	}
	if order.Status == OrderStatusCancelled && order.CancelledAt == nil {
		now := time.Now()
		order.CancelledAt = &now
	}

	// Remove from open orders once terminal
	terminal := isTerminalOrderStatus(order.Status)
	if terminal {
		delete(c.openOrders, internalID)
		delete(c.brokerOrderIndex, orderID)
	}

	c.orderMu.Unlock()

	// Drop the log-dedupe signature outside orderMu so a later frame or a
	// reused broker id logs fresh at INFO instead of being swallowed as a
	// repeat.
	if terminal {
		c.forgetOrderStatusLog(orderID)
	}
}

// logOrderStatus emits the order-status line, demoting verbatim repeats to
// Debug. IBKR re-sends orderStatus frames for unchanged working orders many
// times per second, so only a change in status/filled/remaining reaches INFO;
// the steady-state churn stays at Debug, which the default level drops. This
// governs the log line alone — state tracking in handleOrderStatus is
// unaffected.
func (c *Connector) logOrderStatus(orderID, status string, filled, remaining, avgPx float64) {
	const format = "Order status - ID: %s, Status: %s, Filled: %.4f, Remaining: %.4f, AvgPrice: %.4f"
	if c.orderStatusChanged(orderID, orderStatusLogSignature(status, filled, remaining)) {
		c.logInfo(format, orderID, status, filled, remaining, avgPx)
		return
	}
	c.logDebug(format, orderID, status, filled, remaining, avgPx)
}

// orderStatusLogSignature is the dedupe key for the order-status log line:
// only a change in one of these fields is worth an INFO line. avgFillPrice is
// omitted deliberately — it moves only alongside filled/remaining.
func orderStatusLogSignature(status string, filled, remaining float64) string {
	return fmt.Sprintf("%s|%.4f|%.4f", status, filled, remaining)
}

// orderStatusChanged reports whether this order-status frame differs from the
// last one logged for orderID, recording the new signature when it does. True
// means the frame earns an INFO line; false means a verbatim repeat that
// belongs at Debug.
func (c *Connector) orderStatusChanged(orderID, sig string) bool {
	c.orderStatusLogMu.Lock()
	defer c.orderStatusLogMu.Unlock()
	if c.orderStatusLogSig == nil {
		c.orderStatusLogSig = make(map[string]string)
	} else if c.orderStatusLogSig[orderID] == sig {
		return false
	}
	c.orderStatusLogSig[orderID] = sig
	return true
}

// forgetOrderStatusLog drops the dedupe signature for a terminal or removed
// order so its slot does not linger in the map and a later reused broker id
// logs fresh.
func (c *Connector) forgetOrderStatusLog(orderID string) {
	c.orderStatusLogMu.Lock()
	delete(c.orderStatusLogSig, orderID)
	c.orderStatusLogMu.Unlock()
}

func (c *Connector) notifyOrderLifecycleFrom(conn *Connection, epoch uint64, fields []string) {
	c.notifyOrderLifecycleReceiptFrom(conn, epoch, fields, previewStatusOrdinary)
}

func (c *Connector) notifyOrderLifecycleReceiptFrom(conn *Connection, epoch uint64, fields []string, disposition previewStatusDisposition) {
	if disposition == previewStatusIgnore {
		return
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if !ok {
		return
	}
	if ev.WhatIf {
		return
	}
	if ev.Type == OrderLifecycleEventExecDetails && ev.RequestID > 0 {
		// An execDetails with a positive request ID answers reqExecutions. It
		// is inventory for the flight that asked, never a live fill callback,
		// so it must not reach the order journal.
		c.deliverRequestedExecution(ev)
		return
	}
	origin := ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}
	// The reader holds the publication read side (rlockPublication).
	defer c.rlockEvidenceForOrderFrame(ev.Type)()
	current := c.SessionReceiptCurrent(origin)
	if disposition == previewStatusUncertain {
		c.dispatchOrderLifecycleReceiptUnderBarrier(origin, ev, current, true)
		return
	}
	if current && ev.Type == OrderLifecycleEventStatus {
		c.handleOrderStatus(fields)
	}
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, current)
}

func (c *Connector) isWhatIfOrderID(orderID int) bool {
	if c == nil || orderID <= 0 {
		return false
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	return conn != nil && conn.IsWhatIfOrderID(orderID)
}

// ReportedOwnOrderForSession returns what the broker reported with this
// client's open order id on binding's socket generation (permanent ID,
// account, reference), and whether it reported it there; a binding to an
// earlier generation or another Connector sees no report. A caller changing
// an order it did not place checks the report names that order (the claim
// checks again under its lock, OrderChangeIdentity).
func (c *Connector) ReportedOwnOrderForSession(binding ConnectorSessionBinding, id int) (ReportedOwnOrder, bool) {
	if c == nil || binding.connector != c || binding.connection == nil {
		return ReportedOwnOrder{}, false
	}
	return binding.connection.reportedOwnOrderAtEpoch(id, binding.epoch)
}

// BrokerNamedOrderID reports whether the broker has named this client's order
// id on binding's socket generation, in an openOrder or an orderStatus, whoever
// it took the order from. A frame is noted here before OrderLifecycleGeneration
// advances for it.
func (c *Connector) BrokerNamedOrderID(binding ConnectorSessionBinding, id int) bool {
	if c == nil || binding.connector != c || binding.connection == nil {
		return false
	}
	return binding.connection.brokerNamedOrderIDAtEpoch(id, binding.epoch)
}

// PlacedOrderID reports whether this Connector placed the broker order id
// as a new order, as opposed to an order an earlier process or another app
// placed and this one only changed. The set lives as long as the Connector.
func (c *Connector) PlacedOrderID(id int) bool {
	if c == nil || id <= 0 {
		return false
	}
	c.orderMu.RLock()
	defer c.orderMu.RUnlock()
	_, placed := c.placedOrderIDs[id]
	return placed
}

// isKnownBrokerOrderID reports whether id names a broker order this
// connector owns: a journaled/open order or an in-flight WhatIf preview.
// Used to keep request-scoped notice recovery off order-scoped msg-204
// errors when the two integer id spaces collide.
func (c *Connector) isKnownBrokerOrderID(id int) bool {
	if c == nil || id <= 0 {
		return false
	}
	brokerID := strconv.Itoa(id)
	c.orderMu.RLock()
	_, indexed := c.brokerOrderIndex[brokerID]
	_, direct := c.openOrders[brokerID]
	c.orderMu.RUnlock()
	return indexed || direct || c.isWhatIfOrderID(id)
}

func (c *Connector) notifyOrderErrorLifecycleUnderBarrier(origin ConnectorSessionBinding, orderID, code int, message, advancedRejectJSON string) {
	if orderID <= 0 || code == 0 || orderWhatIfInformationalError(code) {
		return
	}
	brokerID := strconv.Itoa(orderID)
	c.orderMu.RLock()
	_, indexed := c.brokerOrderIndex[brokerID]
	_, direct := c.openOrders[brokerID]
	_, staged := c.stagedOrderIDs[orderID]
	c.orderMu.RUnlock()
	if !indexed && !direct && !staged {
		return
	}
	message = orderBrokerErrorMessage(code, message, advancedRejectJSON)
	ev := OrderLifecycleEvent{
		Type:      OrderLifecycleEventError,
		Staged:    staged && !indexed && !direct,
		OrderID:   orderID,
		ErrorCode: code,
		Status:    orderBrokerErrorStatus(code),
		Message:   message,
	}
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, c.SessionReceiptCurrent(origin))
}

func (c *Connector) dispatchOrderLifecycleUnderBarrier(origin ConnectorSessionBinding, ev OrderLifecycleEvent, current bool) {
	c.dispatchOrderLifecycleReceiptUnderBarrier(origin, ev, current, false)
}

func (c *Connector) dispatchOrderLifecycleReceiptUnderBarrier(origin ConnectorSessionBinding, ev OrderLifecycleEvent, current, uncertain bool) {
	c.orderLifecycleGeneration.Add(1)
	c.orderLifecycleMu.RLock()
	handlers := append([]orderLifecycleHandlerEntry(nil), c.orderLifecycle...)
	c.orderLifecycleMu.RUnlock()
	receipt := OrderLifecycleReceipt{Session: origin, Event: ev, Uncertain: uncertain}
	for _, handler := range handlers {
		if handler.receipt != nil {
			handler.receipt(receipt)
		} else if current && !uncertain && handler.legacy != nil {
			handler.legacy(ev)
		}
	}
}

func orderBrokerErrorStatus(code int) string {
	switch code {
	case 103, 110, 201:
		return "Rejected"
	case 202:
		return "Cancelled"
	default:
		return ""
	}
}

func orderBrokerErrorMessage(code int, message, advancedRejectJSON string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		message = getErrorDescription(code)
	}
	if advancedRejectJSON = strings.TrimSpace(advancedRejectJSON); advancedRejectJSON != "" {
		if message != "" {
			message += "; "
		}
		message += "advanced_reject_json=" + advancedRejectJSON
	}
	if message == "" {
		return fmt.Sprintf("broker error %d", code)
	}
	return fmt.Sprintf("broker error %d: %s", code, message)
}

func isNumeric(value string) bool {
	if value == "" {
		return false
	}
	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return true
	}
	return false
}

func mapIBOrderType(orderType string) OrderType {
	switch strings.ToUpper(orderType) {
	case "MKT":
		return OrderTypeMarket
	case "LMT":
		return OrderTypeLimit
	case "STP":
		return OrderTypeStop
	case "STP LMT", "STPLMT":
		return OrderTypeStopLimit
	case "MOC":
		return OrderTypeMOC
	case "LOC":
		return OrderTypeLOC
	case "PEG MID", "PEGMID", "PEGMIDPT":
		return OrderTypePegMid
	default:
		return OrderType(strings.ToUpper(orderType))
	}
}

func mapIBTimeInForce(tif string) TimeInForce {
	switch strings.ToUpper(tif) {
	case "DAY":
		return TimeInForceDay
	case "GTC":
		return TimeInForceGTC
	case "IOC":
		return TimeInForceIOC
	case "FOK":
		return TimeInForceFOK
	case "GTD":
		return TimeInForceGTD
	case "OPG":
		return TimeInForceOPG
	default:
		return TimeInForce(strings.ToUpper(tif))
	}
}

func mapIBOrderStatus(status string, filled, remaining float64) OrderStatus {
	s := strings.ToLower(status)
	switch s {
	case "pendingsubmit", "apipending":
		return OrderStatusPending
	case "presubmitted":
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		return OrderStatusSubmitted
	case "submitted", "pendingcancel":
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		if remaining == 0 && filled > 0 {
			return OrderStatusFilled
		}
		return OrderStatusSubmitted
	case "partiallyfilled":
		return OrderStatusPartial
	case "filled":
		return OrderStatusFilled
	case "cancelled", "apicancelled":
		return OrderStatusCancelled
	case "inactive", "rejected", "error":
		return OrderStatusRejected
	case "expired":
		return OrderStatusExpired
	case "completed":
		return OrderStatusFilled
	default:
		if remaining == 0 && filled > 0 {
			return OrderStatusFilled
		}
		if filled > 0 && remaining > 0 {
			return OrderStatusPartial
		}
		return OrderStatus(strings.ToUpper(status))
	}
}

func isTerminalOrderStatus(status OrderStatus) bool {
	switch status {
	case OrderStatusFilled, OrderStatusCancelled, OrderStatusRejected, OrderStatusExpired:
		return true
	default:
		return false
	}
}
