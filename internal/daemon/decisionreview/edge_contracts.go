// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/marketcal"
)

// Contract is a traded contract whose closes the review needs.
type Contract struct {
	ConID    int64
	Symbol   string
	Currency string
	// Option marks a live option contract. Its closes are worth keeping
	// because the broker drops them at expiry. They are read by contract
	// id alone, and a failed read never degrades the publication: the
	// statement marks still score the contract.
	Option bool
}

// TradedContracts lists the stocks traded since from and the options among them
// that are still alive at now, by contract id.
func TradedContracts(statements []flexstmt.Statement, from, now time.Time) []Contract {
	byConID := map[int64]Contract{}
	expiry := map[int64]string{}
	for _, statement := range statements {
		for _, instrument := range statement.Instruments {
			if instrument.ConID != 0 && instrument.Expiry != "" {
				expiry[instrument.ConID] = instrument.Expiry
			}
		}
	}
	// An option is listed through its expiry day in New York: its last
	// bar forms at that day's close, which UTC's date leaves three hours
	// later.
	today := now.In(marketcal.NewYork()).Format("2006-01-02")
	for _, statement := range statements {
		for _, trade := range statement.Trades {
			if trade.ConID == 0 || trade.ExecutedAt.Before(from) {
				continue
			}
			switch {
			case trade.AssetClass == "STK" || trade.AssetClass == "ETF":
				byConID[trade.ConID] = Contract{ConID: trade.ConID, Symbol: trade.Symbol, Currency: trade.Currency}
			case trade.AssetClass == "OPT" && expiryDay(expiry[trade.ConID]) >= today:
				// Only a contract still alive has history at the broker.
				byConID[trade.ConID] = Contract{ConID: trade.ConID, Symbol: trade.Symbol, Currency: trade.Currency, Option: true}
			}
		}
	}
	ids := make([]int64, 0, len(byConID))
	for conid := range byConID {
		ids = append(ids, conid)
	}
	slices.Sort(ids)
	out := make([]Contract, 0, len(ids))
	for _, conid := range ids {
		out = append(out, byConID[conid])
	}
	return out
}

// expiryDay normalises a statement expiry (2026-03-20 or 20260320) to
// 2006-01-02, or "" when it is absent or unreadable.
func expiryDay(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "-", "")
	if len(value) != 8 {
		return ""
	}
	return value[:4] + "-" + value[4:6] + "-" + value[6:]
}
