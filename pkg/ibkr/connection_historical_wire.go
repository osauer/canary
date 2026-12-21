// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"fmt"
	"strconv"
)

// sendExactHistoricalStockRouteRequest is the positive-ConID contract-details
// encoder used only by the FEE_RATE fallback. It checks the socket epoch before
// writer access so reconnect cannot redirect the request.
func (c *Connection) sendExactHistoricalStockRouteRequest(ctx context.Context, contract Contract, reqID int, epoch uint64) error {
	c.registerReqAlias(ctx, reqID, contract)
	fields := []any{
		reqContractData,
		8,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		"",
		contract.Right,
		"",
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		0,
		contract.SecIDType,
		contract.SecID,
		"",
	}
	return c.sendMessageWithTypeContextForEpoch(ctx, c.encodeMsg(fields...), RequestTypeGeneral, epoch, true)
}

// requestHistoricalDailyFeeRateForEpoch is the closed, epoch-bound FEE_RATE encoder.
func (c *Connection) requestHistoricalDailyFeeRateForEpoch(
	ctx context.Context,
	contract Contract,
	lookbackDays int,
	epoch uint64,
	beforeSend func(int),
) (int, error) {
	if !c.IsConnected() || c.BrokerSessionEpoch() != epoch {
		return 0, &HistoricalRequestError{Category: HistoricalFailureGatewayUnavailable}
	}
	if err := c.requireServerVersion("RequestHistoricalData"); err != nil {
		return 0, err
	}
	if contract.ConID <= 0 || !HistoricalFeeRateUSRouteSupported(contract, true) {
		return 0, &HistoricalDataValidationError{Reason: "unsupported_market_calendar"}
	}
	reqID, err := c.reserveRequestID(nil)
	if err != nil {
		return 0, err
	}
	multiplier := ""
	if contract.Multiplier != 0 {
		multiplier = strconv.Itoa(contract.Multiplier)
	}
	fields := []any{
		reqHistoricalData,
		reqID,
		contract.ConID,
		contract.Symbol,
		contract.SecType,
		contract.Expiry,
		"",
		contract.Right,
		multiplier,
		contract.Exchange,
		contract.PrimaryExch,
		contract.Currency,
		contract.LocalSymbol,
		contract.TradingClass,
		false,
	}
	if contract.SecIDType != "" || contract.SecID != "" {
		fields = append(fields, contract.SecIDType, contract.SecID)
	}
	fields = append(fields,
		"",
		"1 day",
		formatHistoricalDuration(lookbackDays),
		true,
		"FEE_RATE",
		2,
		false,
		"",
	)
	if beforeSend != nil {
		beforeSend(reqID)
	}
	if err := c.sendMessageWithTypeContextForEpoch(ctx, c.encodeMsg(fields...), RequestTypeHistorical, epoch, true); err != nil {
		return 0, fmt.Errorf("failed to request historical FEE_RATE data: %w", err)
	}
	return reqID, nil
}

func (c *Connection) cancelHistoricalDataForEpoch(ctx context.Context, reqID int, epoch uint64) error {
	if reqID <= 0 {
		return nil
	}
	msg := c.encodeMsg(cancelHistoricalData, 1, reqID)
	return c.sendMessageWithTypeContextForEpoch(ctx, msg, RequestTypeHistorical, epoch, true)
}
