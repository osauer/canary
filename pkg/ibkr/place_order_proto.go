// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	protoWireVarint  = 0
	protoWireFixed64 = 1
	protoWireBytes   = 2

	protoPlaceOrderMsgID = placeOrder + protoBufMsgID

	minProtoInt32 = -1 << 31
	maxProtoInt32 = 1<<31 - 1
)

func encodePlaceOrderProtoFrame(order *IBKROrder) ([]byte, error) {
	body, err := encodePlaceOrderProtoBody(order)
	if err != nil {
		return nil, err
	}
	msg := make([]byte, 0, 4+len(body))
	msg = binary.BigEndian.AppendUint32(msg, uint32(protoPlaceOrderMsgID))
	msg = append(msg, body...)
	return msg, nil
}

func encodePlaceOrderProtoBody(order *IBKROrder) ([]byte, error) {
	if err := validatePlaceOrderProtoSupported(order); err != nil {
		return nil, err
	}

	contract, err := encodePlaceOrderContractProto(order)
	if err != nil {
		return nil, err
	}
	orderMsg, err := encodePlaceOrderOrderProto(order)
	if err != nil {
		return nil, err
	}

	orderID, err := protoInt32("orderID", order.OrderID)
	if err != nil {
		return nil, err
	}
	var body []byte
	body = protoAppendInt32(body, 1, orderID)
	body = protoAppendMessage(body, 2, contract)
	body = protoAppendMessage(body, 3, orderMsg)
	// No field 4 (attachedOrders, TWS 10.45+): the official client never
	// sends it, and its mere presence routes the order through the server's
	// 10354 "attaching stop-loss or profit-taker is not allowed" check.
	return body, nil
}

func encodePlaceOrderContractProto(order *IBKROrder) ([]byte, error) {
	conID, err := protoConID("conID", order.ConID)
	if err != nil {
		return nil, err
	}
	var msg []byte
	msg = protoAppendInt32(msg, 1, conID)
	msg = protoAppendString(msg, 2, order.Symbol)
	msg = protoAppendString(msg, 3, strings.ToUpper(order.SecType))
	msg = protoAppendString(msg, 4, order.Expiry)
	if order.Strike != 0 {
		msg = protoAppendDouble(msg, 5, order.Strike)
	}
	msg = protoAppendString(msg, 6, strings.ToUpper(order.Right))
	// Contract.7 is a double; the official client sends
	// Double.parseDouble(multiplier) (EClientUtils.java:371).
	multiplier, present, err := placeOrderProtoMultiplier(order.Multiplier)
	if err != nil {
		return nil, err
	}
	if present {
		msg = protoAppendDouble(msg, 7, multiplier)
	}
	msg = protoAppendString(msg, 8, order.Exchange)
	msg = protoAppendString(msg, 9, order.PrimaryExch)
	msg = protoAppendString(msg, 10, order.Currency)
	msg = protoAppendString(msg, 11, order.LocalSymbol)
	msg = protoAppendString(msg, 12, order.TradingClass)
	msg = protoAppendString(msg, 13, order.SecIDType)
	msg = protoAppendString(msg, 14, order.SecID)
	for i, leg := range order.ComboLegs {
		legMsg, err := encodeComboLegProto(i, leg)
		if err != nil {
			return nil, err
		}
		msg = protoAppendMessage(msg, 20, legMsg)
	}
	return msg, nil
}

// placeOrderProtoMultiplier reads the contract multiplier as the double the
// broker takes. Empty is absent. Anything but a plain positive decimal is
// refused: sent otherwise, the broker would read a contract other than the
// one reviewed.
func placeOrderProtoMultiplier(raw string) (float64, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false, nil
	}
	dots := 0
	for _, r := range raw {
		switch {
		case r == '.':
			dots++
		case r < '0' || r > '9':
			dots = 2
		}
	}
	value, err := strconv.ParseFloat(raw, 64)
	if dots > 1 || err != nil || !(value > 0) || math.IsInf(value, 0) {
		return 0, false, unsupportedPlaceOrderProtoValue("multiplier", raw, "a positive decimal number")
	}
	return value, true, nil
}

func encodeComboLegProto(i int, leg ComboLeg) ([]byte, error) {
	conID, err := protoConID(fmt.Sprintf("comboLegs[%d].conID", i), leg.ConID)
	if err != nil {
		return nil, err
	}
	ratio, err := protoInt32(fmt.Sprintf("comboLegs[%d].ratio", i), leg.Ratio)
	if err != nil {
		return nil, err
	}
	openClose, err := protoInt32(fmt.Sprintf("comboLegs[%d].openClose", i), leg.OpenClose)
	if err != nil {
		return nil, err
	}
	var msg []byte
	msg = protoAppendInt32(msg, 1, conID)
	msg = protoAppendInt32(msg, 2, ratio)
	msg = protoAppendString(msg, 3, strings.ToUpper(strings.TrimSpace(leg.Action)))
	msg = protoAppendString(msg, 4, strings.ToUpper(strings.TrimSpace(leg.Exchange)))
	// As the official encoder writes every leg (EClientUtils.java
	// createComboLegProto, ComboLeg() defaults): openClose, shortSalesSlot 0
	// and exemptCode -1 are always present; designatedLocation and
	// perLegPrice stay unset.
	msg = protoAppendInt32(msg, 5, openClose)
	msg = protoAppendInt32(msg, 6, 0)
	msg = protoAppendInt32(msg, 8, -1)
	return msg, nil
}

func encodePlaceOrderOrderProto(order *IBKROrder) ([]byte, error) {
	var clientID, parentID, displaySize, ocaType, triggerMethod, deltaNeutralConID, deltaNeutralShortSaleSlot, origin, shortSaleSlot int32
	for _, field := range []struct {
		name  string
		value int
		out   *int32
	}{
		{"clientID", order.ClientID, &clientID},
		{"parentID", order.ParentID, &parentID},
		{"displaySize", order.DisplaySize, &displaySize},
		{"ocaType", order.OcaType, &ocaType},
		{"triggerMethod", order.TriggerMethod, &triggerMethod},
		{"deltaNeutralConID", order.DeltaNeutralConID, &deltaNeutralConID},
		{"deltaNeutralShortSaleSlot", order.DeltaNeutralShortSaleSlot, &deltaNeutralShortSaleSlot},
		{"origin", order.Origin, &origin},
		{"shortSaleSlot", order.ShortSaleSlot, &shortSaleSlot},
	} {
		value, err := protoInt32(field.name, field.value)
		if err != nil {
			return nil, err
		}
		*field.out = value
	}
	var msg []byte
	msg = protoAppendInt32(msg, 1, clientID)
	msg = protoAppendInt64(msg, 3, int64(order.PermID))
	msg = protoAppendInt32(msg, 4, parentID)
	msg = protoAppendString(msg, 5, strings.ToUpper(order.Action))
	msg = protoAppendString(msg, 6, strconv.Itoa(order.TotalQty))
	msg = protoAppendInt32(msg, 7, displaySize)
	msg = protoAppendString(msg, 8, strings.ToUpper(order.OrderType))
	if order.LmtPrice != 0 || order.LmtPriceSet {
		msg = protoAppendDouble(msg, 9, order.LmtPrice)
	}
	if order.AuxPrice != 0 {
		msg = protoAppendDouble(msg, 10, order.AuxPrice)
	}
	msg = protoAppendString(msg, 11, strings.ToUpper(order.TIF))
	msg = protoAppendString(msg, 12, order.Account)
	if order.OutsideRth {
		msg = protoAppendBool(msg, 19, true)
	}
	// IBKR Order.proto: ocaGroup=27, ocaType=30 (one-cancels-all).
	msg = protoAppendString(msg, 27, order.OcaGroup)
	msg = protoAppendString(msg, 28, order.OrderRef)
	msg = protoAppendInt32(msg, 30, ocaType)
	msg = protoAppendInt32(msg, 31, triggerMethod)
	if order.TrailingPercent != 0 {
		msg = protoAppendDouble(msg, 22, order.TrailingPercent)
	}
	if order.TrailStopPrice != 0 {
		msg = protoAppendDouble(msg, 23, order.TrailStopPrice)
	}
	msg = protoAppendInt32(msg, 43, deltaNeutralConID)
	msg = protoAppendInt32(msg, 46, deltaNeutralShortSaleSlot)
	// IBKR Order.proto: algoStrategy=61, algoParams=62 (string map).
	if order.AdaptivePriority != "" {
		msg = protoAppendString(msg, 61, "Adaptive")
		entry := protoAppendString(nil, 1, "adaptivePriority")
		entry = protoAppendString(entry, 2, order.AdaptivePriority)
		msg = protoAppendMessage(msg, 62, entry)
	}
	if order.WhatIf {
		msg = protoAppendBool(msg, 65, true)
	}
	if order.Transmit {
		msg = protoAppendBool(msg, 66, true)
	}
	msg = protoAppendString(msg, 68, order.OpenClose)
	msg = protoAppendInt32(msg, 69, origin)
	msg = protoAppendInt32(msg, 70, shortSaleSlot)
	msg = protoAppendInt32(msg, 72, -1)
	msg = protoAppendDouble(msg, 76, order.DiscretionaryAmt)
	msg = protoAppendInt32(msg, 88, 0)
	msg = protoAppendDouble(msg, 89, 0)
	msg = protoAppendDouble(msg, 91, 0)
	if order.LmtPriceOffset != 0 {
		msg = protoAppendDouble(msg, 99, order.LmtPriceOffset)
	}
	msg = protoAppendInt32(msg, 98, 0)
	msg = protoAppendMessage(msg, 105, nil)
	return msg, nil
}

// OCA types IBKR accepts (Order.ocaType): when a member fills, wholly or in
// part, the group's remaining orders are cancelled with block, reduced with
// block, or reduced without block. "With block" routes one member at a
// time, so two members can never fill at once (overfill protection).
const (
	OcaTypeCancelWithBlock = 1
	OcaTypeReduceWithBlock = 2
	OcaTypeReduceNonBlock  = 3
)

// validatePlaceOrderOCA holds an order to a complete one-cancels-all
// membership or none: a group names a type and a type names a group.
func validatePlaceOrderOCA(order *IBKROrder) error {
	group := strings.TrimSpace(order.OcaGroup)
	switch {
	case group == "" && order.OcaType == 0:
		return nil
	case group == "":
		return fmt.Errorf("protobuf placeOrder ocaType %d needs an ocaGroup", order.OcaType)
	case order.OcaType < OcaTypeCancelWithBlock || order.OcaType > OcaTypeReduceNonBlock:
		return unsupportedPlaceOrderProtoValue("ocaType", strconv.Itoa(order.OcaType), "1, 2 or 3 with an ocaGroup")
	}
	return nil
}

// validatePlaceOrderProtoSupported refuses any order the protobuf place frame
// cannot carry exactly: a shape outside the supported ones, or a value in a
// field the encoder does not send. The checks run in a fixed order, which
// decides the reason given when several apply.
func validatePlaceOrderProtoSupported(order *IBKROrder) error {
	if order == nil {
		return fmt.Errorf("order is nil")
	}
	if err := validateAdaptiveOrder(order); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value int
	}{
		{"orderID", order.OrderID},
		{"clientID", order.ClientID},
		{"conID", order.ConID},
		{"totalQty", order.TotalQty},
	} {
		if err := validateProtoInt32(field.name, field.value); err != nil {
			return err
		}
	}

	secType := strings.ToUpper(order.SecType)
	orderType := strings.ToUpper(strings.TrimSpace(order.OrderType))
	if err := validatePlaceOrderKind(order, secType, orderType); err != nil {
		return err
	}
	if err := validatePlaceOrderLimitDayInstrument(order, secType, orderType); err != nil {
		return err
	}
	if err := validatePlaceOrderTriggerMethod(orderType, order.TriggerMethod); err != nil {
		return err
	}
	tif := strings.ToUpper(order.TIF)
	gtcTrail := tif == "GTC" && (orderType == "TRAIL" || orderType == "TRAIL LIMIT" || orderType == "STP")
	if tif != "DAY" && !gtcTrail {
		return unsupportedPlaceOrderProtoValue("tif", order.TIF, "DAY, or GTC for TRAIL/TRAIL LIMIT")
	}
	if err := validateProtoOrderTypePrices(orderType, order); err != nil {
		return err
	}
	if err := validatePlaceOrderContractTerms(order, secType); err != nil {
		return err
	}

	if _, _, err := placeOrderProtoMultiplier(order.Multiplier); err != nil {
		return err
	}
	if err := validatePlaceOrderOCA(order); err != nil {
		return err
	}
	return validatePlaceOrderUnsentFields(order)
}

// validatePlaceOrderKind admits the instruments and order types the frame
// supports. A fixed stop is only the releasing child of a stock entry, a sell
// under a buy or a buy over a sale (submitStockEntryStop pairs the sides), and
// only a fixed stop has a parent.
func validatePlaceOrderKind(order *IBKROrder, secType, orderType string) error {
	if secType != "STK" && secType != "ETF" && secType != "OPT" && secType != "BAG" && secType != "CASH" && secType != "FUT" && !IsBillOrBond(secType) {
		return unsupportedPlaceOrderProtoValue("secType", order.SecType, "STK/ETF/OPT/BAG/BILL/BOND/CASH/FUT only")
	}
	if orderType != "LMT" && orderType != "TRAIL" && orderType != "TRAIL LIMIT" && orderType != "STP" {
		return unsupportedPlaceOrderProtoValue("orderType", order.OrderType, "LMT/TRAIL/TRAIL LIMIT only")
	}
	if orderType == "STP" && (secType != "STK" || order.ParentID <= 0 || order.TIF != "GTC" || order.TriggerMethod != 2 || order.OutsideRth || (!order.Transmit && !order.WhatIf)) {
		return fmt.Errorf("fixed stop is supported only as an attached regular-session stock child")
	}
	if order.ParentID != 0 && orderType != "STP" {
		return unsupportedPlaceOrderProtoField("parentID")
	}
	return nil
}

// validatePlaceOrderLimitDayInstrument holds bills, bonds, futures and
// currency conversions to a limit order for the day, each with its own terms.
// Other instruments pass.
func validatePlaceOrderLimitDayInstrument(order *IBKROrder, secType, orderType string) error {
	if !IsBillOrBond(secType) && secType != "FUT" && secType != "CASH" {
		return nil
	}
	if orderType != "LMT" {
		return unsupportedPlaceOrderProtoValue("orderType", order.OrderType, "LMT only for "+secType)
	}
	if tif := strings.ToUpper(strings.TrimSpace(order.TIF)); tif != "DAY" {
		return unsupportedPlaceOrderProtoValue("tif", order.TIF, "DAY only for "+secType)
	}
	switch secType {
	case "FUT":
		// A future (the index hedge and its permission check): in regular
		// hours on its exact contract, expiry and multiplier.
		if order.OutsideRth {
			return unsupportedPlaceOrderProtoField("outsideRth")
		}
		if order.ConID <= 0 || strings.TrimSpace(order.Expiry) == "" || strings.TrimSpace(order.Multiplier) == "" || strings.TrimSpace(order.Exchange) == "" {
			return fmt.Errorf("protobuf placeOrder FUT requires conID, expiry, multiplier and exchange")
		}
		if order.Right != "" || order.Strike != 0 || len(order.ComboLegs) != 0 {
			return fmt.Errorf("protobuf placeOrder FUT takes no right, strike or combo legs")
		}
	case "CASH":
		// A currency conversion: on IDEALPRO in the regular order shape,
		// nothing else.
		if !strings.EqualFold(strings.TrimSpace(order.Exchange), "IDEALPRO") {
			return unsupportedPlaceOrderProtoValue("exchange", order.Exchange, "IDEALPRO only for CASH")
		}
		if order.OutsideRth {
			return unsupportedPlaceOrderProtoField("outsideRth")
		}
	default:
		// A bill or bond: on a contract id, quantity and price on the
		// line's grid.
		if err := validateBondOrder(order); err != nil {
			return fmt.Errorf("protobuf placeOrder %s: %w", secType, err)
		}
	}
	return nil
}

// validatePlaceOrderContractTerms requires the terms that identify an option
// and refuses option terms on anything else. A combo has its legs instead. A
// future's terms are checked with its instrument.
func validatePlaceOrderContractTerms(order *IBKROrder, secType string) error {
	switch secType {
	case "FUT":
		return nil
	case "OPT":
		if strings.TrimSpace(order.Expiry) == "" {
			return fmt.Errorf("protobuf placeOrder OPT requires expiry")
		}
		right := strings.ToUpper(strings.TrimSpace(order.Right))
		if right != "C" && right != "P" {
			return unsupportedPlaceOrderProtoValue("right", order.Right, "C/P only")
		}
		if order.Strike <= 0 {
			return fmt.Errorf("protobuf placeOrder OPT requires positive strike")
		}
		if strings.TrimSpace(order.Multiplier) == "" {
			return fmt.Errorf("protobuf placeOrder OPT requires multiplier")
		}
		return nil
	case "BAG":
		if err := validateComboLegs(order.ComboLegs); err != nil {
			return err
		}
	default:
		if len(order.ComboLegs) != 0 {
			return unsupportedPlaceOrderProtoField("comboLegs")
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"expiry", order.Expiry},
		{"right", order.Right},
		{"multiplier", order.Multiplier},
	} {
		if field.value != "" {
			return unsupportedPlaceOrderProtoField(field.name)
		}
	}
	if order.Strike != 0 {
		return unsupportedPlaceOrderProtoField("strike")
	}
	return nil
}

// validatePlaceOrderUnsentFields refuses a value in any field the encoder does
// not send, so nothing the caller asked for is dropped silently.
func validatePlaceOrderUnsentFields(order *IBKROrder) error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{"goodAfterTime", order.GoodAfterTime},
		{"goodTillDate", order.GoodTillDate},
		{"faGroup", order.FaGroup},
		{"faMethod", order.FaMethod},
		{"faPercentage", order.FaPercentage},
		{"faProfile", order.FaProfile},
		{"modelCode", order.ModelCode},
		{"designatedLocation", order.DesignatedLocation},
		{"rule80A", order.Rule80A},
		{"settlingFirm", order.SettlingFirm},
		{"deltaNeutralOrderType", order.DeltaNeutralOrderType},
		{"deltaNeutralSettlingFirm", order.DeltaNeutralSettlingFirm},
		{"deltaNeutralClearingAccount", order.DeltaNeutralClearingAccount},
		{"deltaNeutralClearingIntent", order.DeltaNeutralClearingIntent},
		{"deltaNeutralOpenClose", order.DeltaNeutralOpenClose},
		{"deltaNeutralDesignatedLocation", order.DeltaNeutralDesignatedLocation},
		{"hedgeType", order.HedgeType},
		{"hedgeParam", order.HedgeParam},
		{"clearingAccount", order.ClearingAccount},
		{"clearingIntent", order.ClearingIntent},
	} {
		if field.value != "" {
			return unsupportedPlaceOrderProtoField(field.name)
		}
	}

	for _, field := range []struct {
		name  string
		value int
	}{
		{"permID", order.PermID},
		{"displaySize", order.DisplaySize},
		{"shortSaleSlot", order.ShortSaleSlot},
		{"minQty", order.MinQty},
		{"auctionStrategy", order.AuctionStrategy},
		{"volatilityType", order.VolatilityType},
		{"deltaNeutralConID", order.DeltaNeutralConID},
		{"deltaNeutralShortSaleSlot", order.DeltaNeutralShortSaleSlot},
		{"continuousUpdate", order.ContinuousUpdate},
		{"referencePriceType", order.ReferencePriceType},
		{"basisPointsType", order.BasisPointsType},
		{"scaleInitLevelSize", order.ScaleInitLevelSize},
		{"scaleSubsLevelSize", order.ScaleSubsLevelSize},
		{"scalePriceAdjustInterval", order.ScalePriceAdjustInterval},
		{"scaleInitPosition", order.ScaleInitPosition},
		{"scaleInitFillQty", order.ScaleInitFillQty},
	} {
		if field.value != 0 {
			return unsupportedPlaceOrderProtoField(field.name)
		}
	}

	if order.ExemptCode != 0 && order.ExemptCode != -1 {
		return unsupportedPlaceOrderProtoField("exemptCode")
	}
	openClose := strings.ToUpper(strings.TrimSpace(order.OpenClose))
	if openClose != "" && openClose != "O" && openClose != "C" {
		return unsupportedPlaceOrderProtoValue("openClose", order.OpenClose, "O/C only")
	}

	for _, field := range []struct {
		name  string
		value float64
	}{
		{"discretionaryAmt", order.DiscretionaryAmt},
		{"percentOffset", order.PercentOffset},
		{"nbboPriceCap", order.NbboPriceCap},
		{"startingPrice", order.StartingPrice},
		{"stockRefPrice", order.StockRefPrice},
		{"delta", order.Delta},
		{"stockRangeLower", order.StockRangeLower},
		{"stockRangeUpper", order.StockRangeUpper},
		{"volatility", order.Volatility},
		{"deltaNeutralAuxPrice", order.DeltaNeutralAuxPrice},
		{"basisPoints", order.BasisPoints},
		{"scalePriceIncrement", order.ScalePriceIncrement},
		{"scalePriceAdjustValue", order.ScalePriceAdjustValue},
		{"scaleProfitOffset", order.ScaleProfitOffset},
	} {
		if field.value != 0 {
			return unsupportedPlaceOrderProtoField(field.name)
		}
	}

	for _, field := range []struct {
		name  string
		value bool
	}{
		{"blockOrder", order.BlockOrder},
		{"sweepToFill", order.SweepToFill},
		{"hidden", order.Hidden},
		{"allOrNone", order.AllOrNone},
		{"eTradeOnly", order.ETradeOnly},
		{"firmQuoteOnly", order.FirmQuoteOnly},
		{"overridePercentageConstraints", order.OverridePercentageConstraints},
		{"deltaNeutralShortSale", order.DeltaNeutralShortSale},
		{"scaleAutoReset", order.ScaleAutoReset},
		{"scaleRandomPercent", order.ScaleRandomPercent},
		{"optOutSmartRouting", order.OptOutSmartRouting},
		{"notHeld", order.NotHeld},
	} {
		if field.value {
			return unsupportedPlaceOrderProtoField(field.name)
		}
	}

	return nil
}

func validateComboLegs(legs []ComboLeg) error {
	if len(legs) < 2 {
		return fmt.Errorf("protobuf placeOrder BAG requires at least two combo legs")
	}
	seen := make(map[int]struct{}, len(legs))
	for i, leg := range legs {
		if err := validateProtoInt32(fmt.Sprintf("comboLegs[%d].conID", i), leg.ConID); err != nil {
			return err
		}
		if err := validateProtoInt32(fmt.Sprintf("comboLegs[%d].ratio", i), leg.Ratio); err != nil {
			return err
		}
		if leg.ConID <= 0 {
			return fmt.Errorf("protobuf placeOrder BAG combo leg %d requires a positive ConID", i)
		}
		if leg.Ratio <= 0 {
			return fmt.Errorf("protobuf placeOrder BAG combo leg %d requires a positive ratio", i)
		}
		action := strings.ToUpper(strings.TrimSpace(leg.Action))
		if action != "BUY" && action != "SELL" {
			return unsupportedPlaceOrderProtoValue(fmt.Sprintf("comboLegs[%d].action", i), leg.Action, "BUY/SELL only")
		}
		if strings.TrimSpace(leg.Exchange) == "" {
			return fmt.Errorf("protobuf placeOrder BAG combo leg %d requires an exchange", i)
		}
		if leg.OpenClose < 0 || leg.OpenClose > 3 {
			return unsupportedPlaceOrderProtoValue(fmt.Sprintf("comboLegs[%d].openClose", i), strconv.Itoa(leg.OpenClose), "IBKR values 0-3")
		}
		if _, exists := seen[leg.ConID]; exists {
			return fmt.Errorf("protobuf placeOrder BAG repeats combo leg ConID %d", leg.ConID)
		}
		seen[leg.ConID] = struct{}{}
	}
	return nil
}

func validatePlaceOrderTriggerMethod(orderType string, method int) error {
	if method == 0 {
		return nil
	}
	if orderType != "TRAIL" && orderType != "TRAIL LIMIT" && orderType != "STP" {
		return unsupportedPlaceOrderProtoValue("triggerMethod", strconv.Itoa(method), "only for TRAIL/TRAIL LIMIT")
	}
	switch method {
	case 1, 2, 3, 4, 7, 8:
		return nil
	default:
		return unsupportedPlaceOrderProtoValue("triggerMethod", strconv.Itoa(method), "IBKR values 1,2,3,4,7,8")
	}
}

func validateProtoOrderTypePrices(orderType string, order *IBKROrder) error {
	hasAmount := order.AuxPrice > 0
	hasPercent := order.TrailingPercent > 0
	switch orderType {
	case "STP":
		if !isPositiveFiniteStockPrice(order.AuxPrice) || order.LmtPrice != 0 || order.TrailStopPrice != 0 || order.TrailingPercent != 0 || order.LmtPriceOffset != 0 {
			return fmt.Errorf("attached stock stop requires only a positive fixed auxPrice")
		}
	case "LMT":
		if strings.EqualFold(order.SecType, "BAG") {
			if !order.LmtPriceSet || math.IsNaN(order.LmtPrice) || math.IsInf(order.LmtPrice, 0) {
				return fmt.Errorf("protobuf placeOrder BAG requires a finite explicit lmtPrice")
			}
		} else if order.LmtPrice <= 0 {
			return fmt.Errorf("protobuf placeOrder requires positive lmtPrice")
		}
		if order.AuxPrice != 0 || order.TrailStopPrice != 0 || order.TrailingPercent != 0 || order.LmtPriceOffset != 0 {
			return fmt.Errorf("protobuf placeOrder LMT does not support populated trail/auxiliary price fields")
		}
	case "TRAIL":
		if order.LmtPrice != 0 {
			return unsupportedPlaceOrderProtoField("lmtPrice")
		}
		if order.TrailStopPrice <= 0 {
			return fmt.Errorf("protobuf placeOrder TRAIL requires positive trailStopPrice")
		}
		if hasAmount == hasPercent {
			return fmt.Errorf("protobuf placeOrder TRAIL requires exactly one of auxPrice or trailingPercent")
		}
		if order.LmtPriceOffset != 0 {
			return unsupportedPlaceOrderProtoField("lmtPriceOffset")
		}
	case "TRAIL LIMIT":
		if order.LmtPrice != 0 {
			return fmt.Errorf("protobuf placeOrder TRAIL LIMIT must use lmtPriceOffset, not lmtPrice")
		}
		if order.TrailStopPrice <= 0 {
			return fmt.Errorf("protobuf placeOrder TRAIL LIMIT requires positive trailStopPrice")
		}
		if hasAmount == hasPercent {
			return fmt.Errorf("protobuf placeOrder TRAIL LIMIT requires exactly one of auxPrice or trailingPercent")
		}
		if order.LmtPriceOffset <= 0 {
			return fmt.Errorf("protobuf placeOrder TRAIL LIMIT requires positive lmtPriceOffset")
		}
	}
	return nil
}

func validateProtoInt32(name string, value int) error {
	_, err := protoInt32(name, value)
	return err
}

// protoInt32 narrows a field to the int32 IBKR's proto declares. A value
// outside that range is refused, never wrapped: wrapped, it would name a
// different contract, order or quantity.
func protoInt32(name string, value int) (int32, error) {
	if value < minProtoInt32 || value > maxProtoInt32 {
		return 0, fmt.Errorf("protobuf placeOrder %s=%d is outside int32 range", name, value)
	}
	return int32(value), nil
}

// protoConID narrows a contract id; zero is absent (a contract named by its
// symbol), a negative id names no contract.
func protoConID(name string, value int) (int32, error) {
	if value < 0 {
		return 0, fmt.Errorf("protobuf placeOrder %s=%d is negative", name, value)
	}
	return protoInt32(name, value)
}

func unsupportedPlaceOrderProtoField(name string) error {
	return fmt.Errorf("protobuf placeOrder does not support populated field %s in this order slice", name)
}

func unsupportedPlaceOrderProtoValue(name, value, supported string) error {
	if value == "" {
		value = "<empty>"
	}
	return fmt.Errorf("protobuf placeOrder does not support %s=%q in this order slice (%s)", name, value, supported)
}

func protoAppendTag(buf []byte, fieldNumber, wireType int) []byte {
	return binary.AppendUvarint(buf, uint64(fieldNumber<<3|wireType))
}

func protoAppendInt32(buf []byte, fieldNumber int, value int32) []byte {
	buf = protoAppendTag(buf, fieldNumber, protoWireVarint)
	return binary.AppendUvarint(buf, uint64(int64(value)))
}

func protoAppendInt64(buf []byte, fieldNumber int, value int64) []byte {
	buf = protoAppendTag(buf, fieldNumber, protoWireVarint)
	return binary.AppendUvarint(buf, uint64(value))
}

func protoAppendBool(buf []byte, fieldNumber int, value bool) []byte {
	buf = protoAppendTag(buf, fieldNumber, protoWireVarint)
	if value {
		return append(buf, 1)
	}
	return append(buf, 0)
}

func protoAppendDouble(buf []byte, fieldNumber int, value float64) []byte {
	buf = protoAppendTag(buf, fieldNumber, protoWireFixed64)
	return binary.LittleEndian.AppendUint64(buf, math.Float64bits(value))
}

func protoAppendString(buf []byte, fieldNumber int, value string) []byte {
	if value == "" {
		return buf
	}
	buf = protoAppendTag(buf, fieldNumber, protoWireBytes)
	buf = binary.AppendUvarint(buf, uint64(len(value)))
	return append(buf, value...)
}

func protoAppendMessage(buf []byte, fieldNumber int, value []byte) []byte {
	buf = protoAppendTag(buf, fieldNumber, protoWireBytes)
	buf = binary.AppendUvarint(buf, uint64(len(value)))
	return append(buf, value...)
}

func (c *Connection) decodeOutboundMessage(msgBytes []byte) []string {
	if c.serverVersion >= minServerVerProtoBufPlaceOrder {
		switch determineMessageID(c.serverVersion, msgBytes) {
		case protoPlaceOrderMsgID:
			return summarizePlaceOrderProtoFrame(msgBytes)
		case protoCancelOrderMsgID:
			return summarizeCancelOrderProtoFrame(msgBytes)
		}
	}
	return c.decodeMessage(msgBytes)
}

func summarizePlaceOrderProtoFrame(msgBytes []byte) []string {
	fields := []string{strconv.Itoa(protoPlaceOrderMsgID), "protobuf", "base_msg_id=" + strconv.Itoa(placeOrder)}
	if len(msgBytes) < 4 {
		return append(fields, "decode_error=truncated")
	}
	summary, err := parsePlaceOrderProtoSummary(msgBytes[4:])
	if err != nil {
		return append(fields, "decode_error="+err.Error())
	}
	fields = append(fields,
		"orderId="+strconv.Itoa(summary.orderID),
		"conId="+strconv.Itoa(summary.conID),
		"symbol="+summary.symbol,
		"secType="+summary.secType,
		"expiry="+summary.expiry,
		"strike="+formatProtoSummaryFloat(summary.strike),
		"right="+summary.right,
		"multiplier="+summary.multiplier,
		"clientID="+strconv.Itoa(summary.clientID),
		"action="+summary.action,
		"qty="+summary.quantity,
		"orderType="+summary.orderType,
		"lmtPrice="+formatProtoSummaryFloat(summary.lmtPrice),
		"auxPrice="+formatProtoSummaryFloat(summary.auxPrice),
		"trailingPercent="+formatProtoSummaryFloat(summary.trailingPercent),
		"trailStopPrice="+formatProtoSummaryFloat(summary.trailStopPrice),
		"lmtPriceOffset="+formatProtoSummaryFloat(summary.lmtPriceOffset),
		"tif="+summary.tif,
		"triggerMethod="+strconv.Itoa(summary.triggerMethod),
		"account="+summary.account,
		"orderRef="+summary.orderRef,
		"outsideRth="+strconv.FormatBool(summary.outsideRth),
		"whatIf="+strconv.FormatBool(summary.whatIf),
		"transmit="+strconv.FormatBool(summary.transmit),
		"openClose="+summary.openClose,
	)
	return fields
}

type placeOrderProtoSummary struct {
	parentID        int
	orderID         int
	conID           int
	symbol          string
	secType         string
	expiry          string
	strike          float64
	right           string
	multiplier      string
	clientID        int
	action          string
	quantity        string
	orderType       string
	lmtPrice        float64
	auxPrice        float64
	trailingPercent float64
	trailStopPrice  float64
	lmtPriceOffset  float64
	tif             string
	triggerMethod   int
	account         string
	orderRef        string
	outsideRth      bool
	whatIf          bool
	transmit        bool
	openClose       string
}

func parsePlaceOrderProtoSummary(body []byte) (placeOrderProtoSummary, error) {
	var summary placeOrderProtoSummary
	err := forEachProtoField(body, func(fieldNumber, wireType int, value []byte) error {
		switch fieldNumber {
		case 1:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.orderID = int(v)
		case 2:
			return parseContractProtoSummary(value, &summary)
		case 3:
			return parseOrderProtoSummary(value, &summary)
		}
		return nil
	})
	return summary, err
}

func parseContractProtoSummary(body []byte, summary *placeOrderProtoSummary) error {
	return forEachProtoField(body, func(fieldNumber, wireType int, value []byte) error {
		switch fieldNumber {
		case 1:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.conID = int(v)
		case 2:
			summary.symbol = string(value)
		case 3:
			summary.secType = string(value)
		case 4:
			summary.expiry = string(value)
		case 5:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.strike = math.Float64frombits(v)
		case 6:
			summary.right = string(value)
		case 7:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.multiplier = formatProtoSummaryFloat(math.Float64frombits(v))
		}
		return nil
	})
}

func parseOrderProtoSummary(body []byte, summary *placeOrderProtoSummary) error {
	return forEachProtoField(body, func(fieldNumber, wireType int, value []byte) error {
		switch fieldNumber {
		case 1:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.clientID = int(v)
		case 4:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.parentID = int(v)
		case 5:
			summary.action = string(value)
		case 6:
			summary.quantity = string(value)
		case 8:
			summary.orderType = string(value)
		case 9:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.lmtPrice = math.Float64frombits(v)
		case 10:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.auxPrice = math.Float64frombits(v)
		case 11:
			summary.tif = string(value)
		case 12:
			summary.account = string(value)
		case 19:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.outsideRth = v != 0
		case 28:
			summary.orderRef = string(value)
		case 31:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.triggerMethod = int(v)
		case 22:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.trailingPercent = math.Float64frombits(v)
		case 23:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.trailStopPrice = math.Float64frombits(v)
		case 65:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.whatIf = v != 0
		case 66:
			v, err := protoVarintValue(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.transmit = v != 0
		case 68:
			summary.openClose = string(value)
		case 99:
			v, err := protoFixed64Value(fieldNumber, wireType, value)
			if err != nil {
				return err
			}
			summary.lmtPriceOffset = math.Float64frombits(v)
		}
		return nil
	})
}

func forEachProtoField(buf []byte, fn func(fieldNumber, wireType int, value []byte) error) error {
	for len(buf) > 0 {
		tag, n := binary.Uvarint(buf)
		if n <= 0 {
			return fmt.Errorf("invalid_tag")
		}
		buf = buf[n:]
		fieldNumber := int(tag >> 3)
		wireType := int(tag & 0x7)
		var value []byte
		switch wireType {
		case protoWireVarint:
			_, n := binary.Uvarint(buf)
			if n <= 0 {
				return fmt.Errorf("invalid_varint_field_%d", fieldNumber)
			}
			value = buf[:n]
			buf = buf[n:]
		case protoWireFixed64:
			if len(buf) < 8 {
				return fmt.Errorf("truncated_fixed64_field_%d", fieldNumber)
			}
			value = buf[:8]
			buf = buf[8:]
		case protoWireBytes:
			length, n := binary.Uvarint(buf)
			if n <= 0 {
				return fmt.Errorf("invalid_length_field_%d", fieldNumber)
			}
			buf = buf[n:]
			if uint64(len(buf)) < length {
				return fmt.Errorf("truncated_bytes_field_%d", fieldNumber)
			}
			value = buf[:length]
			buf = buf[length:]
		default:
			return fmt.Errorf("unsupported_wire_%d_field_%d", wireType, fieldNumber)
		}
		if err := fn(fieldNumber, wireType, value); err != nil {
			return err
		}
	}
	return nil
}

func protoVarintValue(fieldNumber, wireType int, value []byte) (uint64, error) {
	if wireType != protoWireVarint {
		return 0, fmt.Errorf("field_%d_not_varint", fieldNumber)
	}
	v, n := binary.Uvarint(value)
	if n <= 0 {
		return 0, fmt.Errorf("field_%d_invalid_varint", fieldNumber)
	}
	return v, nil
}

func protoFixed64Value(fieldNumber, wireType int, value []byte) (uint64, error) {
	if wireType != protoWireFixed64 {
		return 0, fmt.Errorf("field_%d_not_fixed64", fieldNumber)
	}
	if len(value) != 8 {
		return 0, fmt.Errorf("field_%d_invalid_fixed64", fieldNumber)
	}
	return binary.LittleEndian.Uint64(value), nil
}

func formatProtoSummaryFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
