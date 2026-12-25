// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Fill is one execution waiting for its quote read. A backfilled
// fill is retained without a read.
type Fill struct {
	Account    string
	Record     rpc.FillQuoteRecord
	Backfilled bool
}

// IsFill reports whether an order event is one execution of a known size.
func IsFill(ev orderbook.OrderJournalEvent) bool {
	return ev.Type == orderbook.OrderJournalEventStatusUpdated && strings.TrimSpace(ev.ExecID) != "" && ev.ExecShares > 0
}

// FromJournal shapes the execution a broker callback reported.
func FromJournal(ev orderbook.OrderJournalEvent, source string) Fill {
	execAt, execSource := execTime(ev.ExecTime, ev.At.UTC())
	rec := rpc.FillQuoteRecord{
		Version: version, ExecID: strings.TrimSpace(ev.ExecID), Source: source, Seen: rpc.FillQuoteSeenCallback,
		Mode: stateio.AccountMode(0, ev.Account), OrderRef: strings.TrimSpace(ev.OrderRef), PermID: ev.PermID,
		Contract: quoteContract(ev.ConID, ev.Symbol, ev.SecType, ev.Currency, ev.LocalSymbol, ev.TradingClass, ev.Expiry, ev.Strike, ev.Right, ev.Multiplier),
		Venue:    strings.TrimSpace(ev.Exchange), Side: sideOf(ev.ExecSide, ev.Action), Quantity: ev.ExecShares, Price: ev.LastFillPrice,
		ExecTime: execAt, ExecTimeSource: execSource, ObservedAt: ev.At.UTC(),
	}
	if ev.ClientIDPresent {
		rec.ClientID = new(ev.ClientID)
	}
	return Fill{Account: ev.Account, Record: rec}
}

// FromExecution shapes one reqExecutions row. An execution placed
// by this daemon's client id is a Canary fill; a legacy row without a client
// id is Canary's only when it carries an order reference (TWS hand orders
// carry none).
func FromExecution(ev ibkrlib.OrderLifecycleEvent, status rpc.TradingStatus, now time.Time) Fill {
	source := rpc.FillQuoteSourceBroker
	if (ev.ClientIDPresent && ev.ClientID == status.ClientID) || (!ev.ClientIDPresent && strings.TrimSpace(ev.OrderRef) != "") {
		source = rpc.FillQuoteSourceCanary
	}
	account := strings.TrimSpace(ev.Account)
	if account == "" {
		account = status.Account
	}
	execAt, execSource := execTime(ev.ExecTime, now)
	rec := rpc.FillQuoteRecord{
		Version: version, ExecID: strings.TrimSpace(ev.ExecID), Source: source, Seen: rpc.FillQuoteSeenPoll,
		Mode: stateio.AccountMode(status.GatewayPort, account), OrderRef: strings.TrimSpace(ev.OrderRef), PermID: ev.PermID,
		Contract: quoteContract(ev.ConID, ev.Symbol, ev.SecType, ev.Currency, ev.LocalSymbol, ev.TradingClass, ev.Expiry, ev.Strike, ev.Right, ev.Multiplier),
		Venue:    strings.TrimSpace(ev.Exchange), Side: sideOf(ev.ExecutionSide, ""), Quantity: ev.Shares, Price: ev.Price,
		ExecTime: execAt, ExecTimeSource: execSource, ObservedAt: now.UTC(),
	}
	if ev.ClientIDPresent {
		rec.ClientID = new(ev.ClientID)
	}

	return Fill{Account: account, Record: rec}
}

// quoteContract is the contract the quote is read for. The execution's
// exchange is the venue that filled, not a routing destination, so the quote
// routes through SMART (IDEALPRO for currency pairs) by contract id.
func quoteContract(conID int, symbol, secType, currency, localSymbol, tradingClass, expiry string, strike float64, right string, multiplier int) rpc.ContractParams {
	secType = strings.ToUpper(strings.TrimSpace(secType))
	exchange := "SMART"
	if secType == "CASH" {
		exchange = "IDEALPRO"
	}
	out := rpc.ContractParams{
		ConID: conID, Symbol: strings.ToUpper(strings.TrimSpace(symbol)), SecType: secType, Exchange: exchange,
		Currency: normCcy(currency), LocalSymbol: strings.TrimSpace(localSymbol), TradingClass: strings.TrimSpace(tradingClass),
		Expiry: strings.TrimSpace(expiry), Strike: strike, Right: strings.ToUpper(strings.TrimSpace(right)), Multiplier: multiplier,
	}
	if secType == "STK" {
		out.Multiplier = 1
	}
	return out
}

// sideOf normalises the broker's execution side (BOT/SLD) or, failing
// that, the order action, to BUY/SELL; empty when neither is known.
func sideOf(executionSide, action string) string {
	switch strings.ToUpper(strings.TrimSpace(executionSide)) {
	case "BOT", "BUY":
		return rpc.OrderActionBuy
	case "SLD", "SELL":
		return rpc.OrderActionSell
	}
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case rpc.OrderActionBuy:
		return rpc.OrderActionBuy
	case rpc.OrderActionSell:
		return rpc.OrderActionSell
	}
	return ""
}

// execTime prefers the broker's execution time when it parses and
// does not sit implausibly after the local receipt; otherwise the receipt.
func execTime(raw string, receipt time.Time) (time.Time, string) {
	if at, ok := orderbook.ParseExecTime(raw); ok && (receipt.IsZero() || !at.After(receipt.Add(execTimeSkew))) {
		return at.UTC(), "broker_exec_time"
	}
	return receipt.UTC(), "receipt"
}
