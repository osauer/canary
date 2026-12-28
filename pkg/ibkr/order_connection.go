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

var placeOrderBaseFields = []string{
	"3", "0", "0", "", "", "", "0.0", "", "", "SMART", "", "USD", "", "", "", "", "BUY", "0", "LMT", "0", "", "DAY", "", "", "", "0", "", "1", "0", "0", "0", "0", "0", "0", "0", "", "0", "", "", "", "", "", "", "", "0", "", "-1", "0", "", "", "0", "", "", "1", "1", "", "0", "", "", "", "", "", "0", "", "", "", "", "0", "", "", "", "", "", "", "", "", "", "", "0", "", "", "0", "0", "", "", "0", "", "0", "0", "0", "0", "", "", "", "", "", "", "0", "", "", "", "", "0", "0", "0", "", ""}

// PlaceOrder sends a placeOrder request using the v45+ wire format. The default
// build returns [ErrTradingDisabled]; the "trading" build enables the raw write
// but does not grant application submit authority. A nil error means the frame
// was written, not that IBKR accepted or finalized the order.
func (c *Connection) PlaceOrder(order *IBKROrder) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.placeOrder(context.Background(), order, nil, nil)
}

// PlacePaperOrder sends a placeOrder request in either build mode, for gate's
// account and only on a login whose accounts the broker lists as paper; see
// [PaperOrderGate] for what is checked. An empty order.Account is set to the
// gate's. The check is not application submit authority. A nil error means the
// frame was written, not that IBKR accepted or finalized the order.
func (c *Connection) PlacePaperOrder(gate PaperOrderGate, order *IBKROrder) error {
	return c.placePaperOrderForEpochGuarded(context.Background(), gate, order, c.BrokerSessionEpoch(), nil)
}

func (c *Connection) placePaperOrderForEpochGuarded(ctx context.Context, gate PaperOrderGate, order *IBKROrder, epoch uint64, guard func() error) error {
	if err := gate.validateSession(c, epoch); err != nil {
		return definitelyUnsent(err)
	}
	if order != nil {
		if err := gate.bindAccount(order); err != nil {
			return definitelyUnsent(err)
		}
	}
	return c.placeOrder(ctx, order, &epoch, gate.wireGuard(c, epoch, guard))
}

func (c *Connection) placeOrderForEpochGuarded(ctx context.Context, order *IBKROrder, epoch uint64, guard func() error) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	return c.placeOrder(ctx, order, &epoch, guard)
}

func (c *Connection) placeOrder(ctx context.Context, order *IBKROrder, expectedEpoch *uint64, guard func() error) error {
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker order context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if order == nil {
		return definitelyUnsent(fmt.Errorf("order is nil"))
	}
	if !c.IsConnected() {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}
	if c.serverVersion > 0 && c.serverVersion < minServerVerProtoBufPlaceOrder {
		return definitelyUnsent(fmt.Errorf("server version %d is too old for placeOrder v45+ encoding; upgrade TWS/IB Gateway", c.serverVersion))
	}

	epoch, err := preparePlaceOrder(order, c, expectedEpoch)
	if err != nil {
		return definitelyUnsent(err)
	}
	if !order.Transmit {
		order.Transmit = true
	}
	order.WhatIf = false
	c.clearWhatIfOrderID(order.OrderID)

	if err := c.sendPlaceOrderFrameGuarded(ctx, order, epoch, guard); err != nil {
		return err
	}

	now := time.Now()
	c.ordersMu.Lock()
	order.Status = "Submitted"
	order.SubmittedTime = now
	if order.CreatedTime.IsZero() {
		order.CreatedTime = now
	}
	if order.Remaining == 0 {
		order.Remaining = order.TotalQty
	}
	c.openOrders[order.OrderID] = order
	c.ordersMu.Unlock()

	return nil
}

// CancelOrder sends a cancelOrder request for an existing order ID. The
// default build returns [ErrTradingDisabled]; the "trading" build enables the
// raw write but does not grant application cancel authority. A nil error means
// the frame was written, not that IBKR confirmed cancellation.
func (c *Connection) CancelOrder(orderID int) error {
	if !tradingEnabled {
		return definitelyUnsent(ErrTradingDisabled)
	}
	epoch, err := c.captureBrokerInstructionEpoch()
	if err != nil {
		return definitelyUnsent(err)
	}
	return c.cancelOrderForEpoch(orderID, epoch)
}

// CancelPaperOrder sends a cancelOrder request in either build mode, only on a
// login whose accounts the broker lists as paper; see [PaperOrderGate] for what
// is checked. The check is not application cancel authority. A nil error means
// the frame was written, not that IBKR confirmed cancellation.
func (c *Connection) CancelPaperOrder(gate PaperOrderGate, orderID int) error {
	return c.cancelPaperOrderForEpochGuarded(context.Background(), gate, orderID, c.BrokerSessionEpoch(), nil)
}

func (c *Connection) cancelPaperOrderForEpochGuarded(ctx context.Context, gate PaperOrderGate, orderID int, epoch uint64, guard func() error) error {
	if err := gate.validateSession(c, epoch); err != nil {
		return definitelyUnsent(err)
	}
	return c.cancelOrderForEpochGuarded(ctx, orderID, epoch, gate.wireGuard(c, epoch, guard))
}

func (c *Connection) cancelOrderForEpoch(orderID int, epoch uint64) error {
	return c.cancelOrderForEpochGuarded(context.Background(), orderID, epoch, nil)
}

func (c *Connection) cancelOrderForEpochGuarded(ctx context.Context, orderID int, epoch uint64, guard func() error) error {
	if ctx == nil {
		return definitelyUnsent(fmt.Errorf("broker cancel context is nil"))
	}
	if err := ctx.Err(); err != nil {
		return definitelyUnsent(err)
	}
	if !c.IsConnected() {
		return definitelyUnsent(fmt.Errorf("not connected to IBKR"))
	}

	msg, err := c.encodeCancelOrderMessage(orderID)
	if err != nil {
		return definitelyUnsent(err)
	}
	if err := c.sendMessageWithTypeContextForEpochGuarded(ctx, msg, RequestTypeOrder, epoch, true, guard); err != nil {
		return err
	}

	return nil
}

func clonePlaceOrderFields() []string {
	fields := make([]string, len(placeOrderBaseFields))
	copy(fields, placeOrderBaseFields)
	return fields
}

func assignPlaceOrderFields(fields []string, order *IBKROrder) {
	setIntField(fields, 1, order.OrderID)
	setIntField(fields, 2, order.ConID)
	setStringField(fields, 3, order.Symbol)
	setStringField(fields, 4, order.SecType)
	setStringField(fields, 5, order.Expiry)
	if order.Strike != 0 {
		setFloatField(fields, 6, order.Strike)
	}
	setStringField(fields, 7, order.Right)
	setStringField(fields, 8, order.Multiplier)
	if order.Exchange != "" {
		setStringField(fields, 9, order.Exchange)
	}
	setStringField(fields, 10, order.PrimaryExch)
	if order.Currency != "" {
		setStringField(fields, 11, order.Currency)
	}
	setStringField(fields, 12, order.LocalSymbol)
	setStringField(fields, 13, order.TradingClass)
	setStringField(fields, 14, order.SecIDType)
	setStringField(fields, 15, order.SecID)
	setStringField(fields, 16, strings.ToUpper(order.Action))
	setIntField(fields, 17, order.TotalQty)
	setStringField(fields, 18, strings.ToUpper(order.OrderType))
	if order.OrderType != "MKT" && order.LmtPrice != 0 {
		setFloatField(fields, 19, order.LmtPrice)
	}
	if order.AuxPrice != 0 {
		setFloatField(fields, 20, order.AuxPrice)
	}
	setStringField(fields, 21, strings.ToUpper(order.TIF))
	setStringField(fields, 22, order.OcaGroup)
	setStringField(fields, 23, order.Account)
	if order.OpenClose != "" {
		setStringField(fields, 24, order.OpenClose)
	}
	setIntFieldWithZero(fields, 25, order.Origin)
	setStringField(fields, 26, order.OrderRef)
	setBoolField(fields, 27, order.Transmit)
	setIntFieldWithZero(fields, 28, order.ParentID)
	setBoolField(fields, 29, order.BlockOrder)
	setBoolField(fields, 30, order.SweepToFill)
	setIntField(fields, 31, order.DisplaySize)
	setIntFieldWithZero(fields, 32, order.TriggerMethod)
	setBoolField(fields, 33, order.OutsideRth)
	setBoolField(fields, 34, order.Hidden)
	if order.DiscretionaryAmt != 0 {
		setFloatField(fields, 36, order.DiscretionaryAmt)
	}
	setStringField(fields, 37, order.GoodAfterTime)
	setStringField(fields, 38, order.GoodTillDate)
	setStringField(fields, 39, order.FaGroup)
	setStringField(fields, 40, order.FaMethod)
	setStringField(fields, 41, order.FaPercentage)
	setStringField(fields, 42, order.FaProfile)
	setStringField(fields, 43, order.ModelCode)
	setIntFieldWithZero(fields, 44, order.ShortSaleSlot)
	setStringField(fields, 45, order.DesignatedLocation)
	if order.ExemptCode != 0 {
		setIntFieldWithZero(fields, 46, order.ExemptCode)
	}
	setIntFieldWithZero(fields, 47, order.OcaType)
	setStringField(fields, 48, order.Rule80A)
	setStringField(fields, 49, order.SettlingFirm)
	setBoolField(fields, 50, order.AllOrNone)
	setIntField(fields, 51, order.MinQty)
	if order.PercentOffset != 0 {
		setFloatField(fields, 52, order.PercentOffset)
	}
	setBoolField(fields, 53, order.ETradeOnly)
	setBoolField(fields, 54, order.FirmQuoteOnly)
	if order.NbboPriceCap != 0 {
		setFloatField(fields, 55, order.NbboPriceCap)
	}
	setIntField(fields, 56, order.AuctionStrategy)
	if order.StartingPrice != 0 {
		setFloatField(fields, 57, order.StartingPrice)
	}
	if order.StockRefPrice != 0 {
		setFloatField(fields, 58, order.StockRefPrice)
	}
	if order.Delta != 0 {
		setFloatField(fields, 59, order.Delta)
	}
	if order.StockRangeLower != 0 {
		setFloatField(fields, 60, order.StockRangeLower)
	}
	if order.StockRangeUpper != 0 {
		setFloatField(fields, 61, order.StockRangeUpper)
	}
	setBoolField(fields, 62, order.OverridePercentageConstraints)
	if order.Volatility != 0 {
		setFloatField(fields, 63, order.Volatility)
	}
	setIntField(fields, 64, order.VolatilityType)
	setStringField(fields, 65, order.DeltaNeutralOrderType)
	if order.DeltaNeutralAuxPrice != 0 {
		setFloatField(fields, 66, order.DeltaNeutralAuxPrice)
	}
	setIntField(fields, 67, order.DeltaNeutralConID)
	setStringField(fields, 68, order.DeltaNeutralSettlingFirm)
	setStringField(fields, 69, order.DeltaNeutralClearingAccount)
	setStringField(fields, 70, order.DeltaNeutralClearingIntent)
	setStringField(fields, 71, order.DeltaNeutralOpenClose)
	setBoolField(fields, 72, order.DeltaNeutralShortSale)
	setIntField(fields, 73, order.DeltaNeutralShortSaleSlot)
	setStringField(fields, 74, order.DeltaNeutralDesignatedLocation)
	setIntField(fields, 75, order.ContinuousUpdate)
	setIntField(fields, 76, order.ReferencePriceType)
	if order.TrailStopPrice != 0 {
		setFloatField(fields, 77, order.TrailStopPrice)
	}
	if order.TrailingPercent != 0 {
		setFloatField(fields, 78, order.TrailingPercent)
	}
	if order.BasisPoints != 0 {
		setFloatField(fields, 79, order.BasisPoints)
	}
	setIntField(fields, 80, order.BasisPointsType)
	setIntField(fields, 81, order.ScaleInitLevelSize)
	setIntField(fields, 82, order.ScaleSubsLevelSize)
	if order.ScalePriceIncrement != 0 {
		setFloatField(fields, 83, order.ScalePriceIncrement)
	}
	if order.ScalePriceAdjustValue != 0 {
		setFloatField(fields, 84, order.ScalePriceAdjustValue)
	}
	setIntField(fields, 85, order.ScalePriceAdjustInterval)
	if order.ScaleProfitOffset != 0 {
		setFloatField(fields, 86, order.ScaleProfitOffset)
	}
	setBoolField(fields, 87, order.ScaleAutoReset)
	setIntField(fields, 88, order.ScaleInitPosition)
	setIntField(fields, 89, order.ScaleInitFillQty)
	setBoolField(fields, 90, order.ScaleRandomPercent)
	setStringField(fields, 91, order.HedgeType)
	setStringField(fields, 92, order.HedgeParam)
	setBoolField(fields, 93, order.OptOutSmartRouting)
	setStringField(fields, 94, order.ClearingAccount)
	setStringField(fields, 95, order.ClearingIntent)
	setBoolField(fields, 96, order.NotHeld)
	setBoolField(fields, placeOrderFieldWhatIf, order.WhatIf)
}

func setStringField(fields []string, idx int, value string) {
	if idx >= len(fields) || value == "" {
		return
	}
	fields[idx] = value
}

func setIntField(fields []string, idx int, value int) {
	if idx >= len(fields) || value == 0 {
		return
	}
	fields[idx] = strconv.Itoa(value)
}

func setIntFieldWithZero(fields []string, idx int, value int) {
	if idx >= len(fields) {
		return
	}
	fields[idx] = strconv.Itoa(value)
}

func setFloatField(fields []string, idx int, value float64) {
	if idx >= len(fields) {
		return
	}
	fields[idx] = strconv.FormatFloat(value, 'f', -1, 64)
}

func setBoolField(fields []string, idx int, value bool) {
	if idx >= len(fields) {
		return
	}
	if value {
		fields[idx] = "1"
	} else {
		fields[idx] = "0"
	}
}

func (c *Connection) setOpenOrderSnapshotObserver(observer func(msgID int, fields []string, epoch uint64)) {
	c.openOrderObserverMu.Lock()
	c.openOrderObserver = observer
	c.openOrderObserverMu.Unlock()
}

func (c *Connection) observeInboundOrderIDAtEpoch(id int, expectedEpoch uint64) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		c.reqIDMu.Unlock()
		return
	}
	c.advanceBrokerIDPastLocked(id)
	c.reqIDMu.Unlock()
}

// ReportedOwnOrder is what the broker reported with an open order of this
// connection's client ID on the current socket generation: its permanent ID,
// account and order reference. Conflicted means the broker reported the same
// order ID twice with a different permanent ID, account or reference; such an
// ID is never claimed.
type ReportedOwnOrder struct {
	PermID     int
	Account    string
	OrderRef   string
	Conflicted bool
}

// OrderChangeIdentity names the open order an explicit-ID send changes, as
// the caller's records hold it: the broker's permanent ID, the account and
// the order reference. It never reaches the wire. An order ID this process
// did not place is claimed below the frontier only when the broker reported
// it on the bound socket generation with this permanent ID and account, and
// this reference when the caller names one (claimOrderIDLocked, under
// reqIDMu).
type OrderChangeIdentity struct {
	PermID   int
	Account  string
	OrderRef string
}

// matches reports whether the broker's report names the order the caller
// means to change.
func (r ReportedOwnOrder) matches(change *OrderChangeIdentity) bool {
	if change == nil || r.Conflicted || change.PermID <= 0 || r.PermID != change.PermID ||
		!strings.EqualFold(strings.TrimSpace(r.Account), strings.TrimSpace(change.Account)) {
		return false
	}
	// A report without a reference does not name an order that has one.
	want := strings.TrimSpace(change.OrderRef)
	return want == "" || strings.TrimSpace(r.OrderRef) == want
}

// observeReportedOwnOrderAtEpoch records an open order the broker reports for
// this connection's client ID, with its permanent ID and account, so a change
// of it may claim its ID below the frontier. With open orders downloaded on
// connection the broker reports every one a previous process placed; once
// the daemon could not resize its own stops after moving from TWS
// to IB Gateway because only orders this process placed counted as owned.
//
// Only exact reports count: a transmitted order (permanent ID set) of this
// client ID, not a what-if, naming an account, and the configured account
// when one is configured. Other clients' orders, which the Master API client
// also receives, never count. Nothing counts on a client-0 connection: TWS
// reports hand orders as client 0, so there a report cannot tell an order
// this client placed from one entered by hand. A second report of the same
// ID with another permanent ID or account marks it conflicted.
func (c *Connection) observeReportedOwnOrderAtEpoch(fields []string, expectedEpoch uint64) {
	if c.config == nil || c.config.ClientID == 0 {
		return
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if len(fields) > 1 && fields[1] != "protobuf" {
		ev, ok = legacyOpenOrderReport(fields, c.serverVersion)
	}
	if !ok || ev.Type != OrderLifecycleEventOpenOrder || ev.WhatIf || !ev.ClientIDPresent || ev.ClientID != c.config.ClientID ||
		ev.OrderID <= 0 || ev.OrderID > maxProtoInt32 || ev.PermID <= 0 {
		return
	}
	account := strings.TrimSpace(ev.Account)
	if account == "" {
		return
	}
	configured := strings.TrimSpace(c.config.Account)
	foreignAccount := configured != "" && !strings.EqualFold(configured, account)
	// Share the final wire guard's evidence interval. A report either lands
	// before the identity comparison or after that protected write finishes.
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		return
	}
	if c.reportedOwnOrderIDs == nil {
		c.reportedOwnOrderIDs = make(map[int]ReportedOwnOrder)
	}
	// A foreign-account report is only a non-authorizing tombstone. Keep it
	// until the socket epoch resets, so reversing two contradictory reports
	// cannot erase the conflict and accidentally grant ownership.
	conflicted := c.observeOrderPermIDLocked(ev.OrderID, ev.PermID)
	next := ReportedOwnOrder{PermID: ev.PermID, Account: account, OrderRef: strings.TrimSpace(ev.OrderRef), Conflicted: foreignAccount || conflicted}
	if prior, seen := c.reportedOwnOrderIDs[ev.OrderID]; seen && (prior.Conflicted || prior.PermID != next.PermID ||
		!strings.EqualFold(prior.Account, next.Account) || prior.OrderRef != next.OrderRef) {
		next.Conflicted = true
	}
	c.reportedOwnOrderIDs[ev.OrderID] = next
}

// A status cannot grant ownership, but a different positive permanent ID
// is negative identity evidence even when its matching openOrder is delayed.
func (c *Connection) observeReportedOrderStatusAtEpoch(fields []string, expectedEpoch uint64) previewStatusDisposition {
	if c.config == nil {
		return previewStatusOrdinary
	}
	ev, ok := ParseOrderLifecycleEvent(fields)
	if !ok || ev.Type != OrderLifecycleEventStatus || ev.OrderID <= 0 || ev.OrderID > maxProtoInt32 ||
		(ev.ClientIDPresent && ev.ClientID != c.config.ClientID) {
		return previewStatusOrdinary
	}
	disposition := c.orderPreviewDisposition(ev.OrderID, expectedEpoch)
	unlockEvidence := c.lockEvidenceChange()
	defer unlockEvidence()
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != expectedEpoch {
		return previewStatusOrdinary
	}
	if c.modifyPreviewIDs[ev.OrderID] {
		disposition = previewStatusUncertain
	}
	// A later terminal/unknown status must win over an older working report
	// collected by recovery. Matching working statuses are normal snapshot data.
	if disposition == previewStatusUncertain || (c.modifyStatusUncertain[ev.OrderID] != 0 && ev.Status != "Submitted" && ev.Status != "PreSubmitted") {
		if c.modifyStatusUncertain == nil {
			c.modifyStatusUncertain = make(map[int]uint64)
		}
		c.modifyStatusSerial++
		c.modifyStatusUncertain[ev.OrderID] = c.modifyStatusSerial
	}
	// Omitted client identity cannot establish a permanent-ID contradiction.
	if c.config.ClientID != 0 && ev.ClientIDPresent && ev.PermID > 0 && c.observeOrderPermIDLocked(ev.OrderID, ev.PermID) {
		if report, exists := c.reportedOwnOrderIDs[ev.OrderID]; exists {
			report.Conflicted = true
			c.reportedOwnOrderIDs[ev.OrderID] = report
		}
	}
	return disposition
}

// observeOrderPermIDLocked never creates an ownership report. reqIDMu is
// held by the caller, and resetOrderIDReadiness clears the constraints.
func (c *Connection) observeOrderPermIDLocked(id, permID int) bool {
	if c.reportedOrderPermIDs == nil {
		c.reportedOrderPermIDs = make(map[int]int)
	}
	if prior, seen := c.reportedOrderPermIDs[id]; seen && prior != permID {
		c.reportedOrderPermIDs[id] = 0
		return true
	}
	c.reportedOrderPermIDs[id] = permID
	return false
}

// Legacy (pre-protobuf) openOrder layout, as IB's EDecoder reads it: a
// message version field below server version 145, then the order ID, eleven
// contract fields, action, quantity, type, limit, aux price, TIF, OCA group,
// account, open/close, origin, order reference, client ID and permanent ID.
const (
	minServerVerOrderContainer = 145
	legacyOpenOrderAccount     = 19
	legacyOpenOrderRef         = 22
	legacyOpenOrderClientID    = 23
	legacyOpenOrderPermID      = 24
)

// legacyOpenOrderReport reads the identity of a legacy openOrder frame (order
// ID, account, reference, client ID, permanent ID) for the inherited-order
// report, by the layout of serverVersion. Servers below protobuf (201) send
// these; Canary cannot place or change an order there, but it can cancel one,
// and a cancel of an order an earlier process placed needs the report.
// What-if responses are not told apart here; one has no permanent ID unless
// it previews a change of an order the broker already names, whose identity
// it then repeats.
func legacyOpenOrderReport(fields []string, serverVersion int) (OrderLifecycleEvent, bool) {
	if len(fields) == 0 || strings.TrimSpace(fields[0]) != strconv.Itoa(msgOpenOrder) {
		return OrderLifecycleEvent{}, false
	}
	start := 1
	if serverVersion < minServerVerOrderContainer {
		start = 2
	}
	if len(fields) <= start+legacyOpenOrderPermID {
		return OrderLifecycleEvent{}, false
	}
	clientID, err := strconv.Atoi(strings.TrimSpace(fields[start+legacyOpenOrderClientID]))
	if err != nil {
		return OrderLifecycleEvent{}, false
	}
	ev := OrderLifecycleEvent{
		Type:            OrderLifecycleEventOpenOrder,
		OrderID:         orderEventInt(fields[start]),
		Account:         strings.TrimSpace(fields[start+legacyOpenOrderAccount]),
		OrderRef:        strings.TrimSpace(fields[start+legacyOpenOrderRef]),
		ClientID:        clientID,
		ClientIDPresent: true,
		PermID:          orderEventInt(fields[start+legacyOpenOrderPermID]),
	}
	return ev, ev.OrderID > 0
}

// ReportedOwnOrder returns what the broker reported on the current socket
// generation with this client's open order id, and whether it reported it.
func (c *Connection) ReportedOwnOrder(id int) (ReportedOwnOrder, bool) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	reported, ok := c.reportedOwnOrderIDs[id]
	return reported, ok
}

// orderChangeWireGuard freezes the caller's intended identity and checks it
// after transport admission, while sendMessage holds the evidence barrier.
// Locally placed orders may precede their first report, but a contradictory
// report never permits a change, including one of this process's own orders.
func (c *Connection) orderChangeWireGuard(id int, epoch uint64, change *OrderChangeIdentity, locallyPlaced bool, next func() error) func() error {
	var want *OrderChangeIdentity
	if change != nil {
		copy := *change
		want = &copy
	}
	return func() error {
		if c.modifyStatusIsUncertain(id, epoch) {
			return fmt.Errorf("%w: order status changed during its preview; refresh open orders and preview again; no order sent", ErrBrokerIDNamespaceConflict)
		}
		report, reported := c.reportedOwnOrderAtEpoch(id, epoch)
		if want != nil && ((!reported && !locallyPlaced) || (reported && !report.matches(want))) {
			return fmt.Errorf("%w: broker report no longer identifies the order to change; no order sent", ErrBrokerIDNamespaceConflict)
		}
		if next != nil {
			return next()
		}
		return nil
	}
}

// reportedOwnOrderAtEpoch is ReportedOwnOrder for one socket generation: a
// caller bound to an earlier generation sees no report.
func (c *Connection) reportedOwnOrderAtEpoch(id int, epoch uint64) (ReportedOwnOrder, bool) {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	if c.brokerSessionEpoch.Load() != epoch {
		return ReportedOwnOrder{}, false
	}
	reported, ok := c.reportedOwnOrderIDs[id]
	return reported, ok
}

func (c *Connection) brokerNamedOrderIDAtEpoch(id int, epoch uint64) bool {
	c.reqIDMu.Lock()
	defer c.reqIDMu.Unlock()
	_, named := c.reportedOrderPermIDs[id]
	return named && c.brokerSessionEpoch.Load() == epoch
}

func (c *Connection) advanceBrokerIDPastLocked(id int) {
	if id <= 0 {
		return
	}
	delete(c.reservedOrderIDs, id)
	delete(c.reservedRequestIDs, id)
	if id >= maxProtoInt32 {
		c.brokerIDExhausted = true
		return
	}
	next := id + 1
	if c.reqIDSeq < next {
		c.reqIDSeq = next
	}
	if c.nextOrderID < next {
		c.nextOrderID = next
	}
}

func inboundOrderID(msgID int, fields []string) (int, bool) {
	if msgID != msgOpenOrder && msgID != msgOrderStatus {
		return 0, false
	}
	var raw string
	if len(fields) > 1 && fields[1] == "protobuf" {
		raw = summaryFieldValue(fields, "orderId=")
	} else {
		start := 1
		if len(fields) > 2 && isNumeric(fields[1]) && isNumeric(fields[2]) {
			start = 2
		}
		if len(fields) <= start {
			return 0, false
		}
		raw = fields[start]
	}
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	return id, err == nil && id > 0 && id <= maxProtoInt32
}

func parseNextValidOrderID(fields []string) (int, bool) {
	for _, idx := range []int{2, 1} {
		if idx >= len(fields) {
			continue
		}
		raw := strings.TrimSpace(fields[idx])
		if raw == "" {
			continue
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id <= 0 {
			continue
		}
		return id, true
	}
	return 0, false
}

func (c *Connection) markWhatIfOrderID(orderID int) {
	if orderID <= 0 {
		return
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	if c.whatIfOrderIDs == nil {
		c.whatIfOrderIDs = make(map[int]struct{})
	}
	c.whatIfOrderIDs[orderID] = struct{}{}
}

func (c *Connection) clearWhatIfOrderID(orderID int) {
	if orderID <= 0 {
		return
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	delete(c.whatIfOrderIDs, orderID)
}

// IsWhatIfOrderID reports whether orderID is currently reserved for broker
// WhatIf evaluation callbacks rather than a working broker order.
func (c *Connection) IsWhatIfOrderID(orderID int) bool {
	if c == nil || orderID <= 0 {
		return false
	}
	c.whatIfOrdersMu.Lock()
	defer c.whatIfOrdersMu.Unlock()
	_, ok := c.whatIfOrderIDs[orderID]
	return ok
}
