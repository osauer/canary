// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"slices"
	"strings"
	"time"
)

// Account updates by request id (reqAccountUpdatesMulti, 76, cancelled by
// 77), and the dated settled-cash schedule of the account stream.

func init() {
	requestNames[reqAcctUpdatesMulti] = "reqAccountUpdatesMulti"
	requestNames[cancelAcctUpdsMulti] = "cancelAccountUpdatesMulti"
}

// ledgerKeys are the values the lightweight feed (ledgerAndNLV) carries: the
// ledger of each currency and the net liquidation (assumed from the
// parameter's name; IBKR's sources list no keys).
var ledgerKeys = []string{
	"CashBalance", "ExchangeRate", "StockMarketValue", "OptionMarketValue", "FuturesPNL", "NetLiquidationByCurrency", "NetLiquidation",
}

// accountUpdatesMulti answers reqAccountUpdatesMulti as IBKR's EDecoder reads
// it: an accountUpdateMulti row per value (version 1, the request id, the
// account, the model code, the key, the value, the currency), then
// accountUpdateMultiEnd (version 1, the request id). ledgerAndNLV limits the
// rows to ledgerKeys. A model the account does not have gets the end only;
// another account is refused. The values are sent once: the subscription
// streams no later change.
func (ss *session) accountUpdatesMulti(reqID int, account, model string, ledgerOnly bool) {
	b := ss.srv.book
	if account != "" && !strings.EqualFold(account, b.Account()) {
		ss.fail(reqID, 321, "Error validating request.-'bW' : cause - Invalid account code")
		return
	}
	b.mu.Lock()
	values := b.accountValuesLocked()
	b.mu.Unlock()
	id := itoa(reqID)
	var out [][]byte
	for _, v := range values {
		if model != "" || ledgerOnly && !slices.Contains(ledgerKeys, v.key) {
			continue
		}
		out = append(out, textMessage(msgAccountUpdateMulti, "1", id, b.Account(), model, v.key, v.value, v.currency))
	}
	out = append(out, textMessage(msgAccountUpdateMultiEnd, "1", id))
	ss.send(out...)
}

// SettledCash is a currency's settled balance on a settlement date.
type SettledCash struct {
	Date   time.Time
	Amount float64
}

// PushSettledCash streams a currency's settled-cash schedule
// (SettledCashByDate) to every subscribed client, as TWS does for a margin
// account: each settlement date with the balance settled by then, the last
// being the cash once every trade has settled. The simulator settles nothing
// itself, so the schedule is the caller's and the initial download carries
// none.
func (s *Server) PushSettledCash(currency string, schedule ...SettledCash) {
	points := make([]string, 0, len(schedule))
	for _, p := range schedule {
		points = append(points, p.Date.Format("20060102")+":"+num2(p.Amount))
	}
	row := textMessage(msgAccountValue, "2", "SettledCashByDate", strings.Join(points, ";"), currency, s.book.Account())
	for _, ss := range s.subscribed() {
		ss.send(row)
	}
}
