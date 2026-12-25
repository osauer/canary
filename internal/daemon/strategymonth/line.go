// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Line is the line a strategy reads and would trade, as IBKR's contract record
// names it, with the calendar of its primary exchange.
type Line struct {
	Version      int              `json:"version"`
	ISIN         string           `json:"isin"`
	ConID        int              `json:"con_id"`
	Symbol       string           `json:"symbol"`
	LocalSymbol  string           `json:"local_symbol,omitempty"`
	TradingClass string           `json:"trading_class,omitempty"`
	PrimaryExch  string           `json:"primary_exchange"`
	Currency     string           `json:"currency"`
	Market       marketcal.Market `json:"market"`
	// At is when IBKR answered it.
	At time.Time `json:"at"`
}

// SameLine reports whether two records name one line on one venue.
func (k *Line) SameLine(o *Line) bool {
	return k != nil && o != nil && k.ConID == o.ConID && strings.EqualFold(k.PrimaryExch, o.PrimaryExch)
}

// Label names the line for a hold, "" without one.
func (k *Line) Label() string {
	if k == nil {
		return ""
	}
	return ListingLabel(ibkrlib.Listing{ConID: k.ConID, Symbol: k.Symbol, TradingClass: k.TradingClass, PrimaryExch: k.PrimaryExch})
}

// ListingLabel names a line for a hold: "contract 9031 IUSE (class
// EUET) on LSEETF".
func ListingLabel(l ibkrlib.Listing) string {
	out := fmt.Sprintf("contract %d %s", l.ConID, nonEmptyString(l.Symbol, "(no symbol)"))
	if l.TradingClass != "" && !strings.EqualFold(l.TradingClass, l.Symbol) {
		out += " (class " + l.TradingClass + ")"
	}
	return out + " on " + nonEmptyString(l.PrimaryExch, nonEmptyString(l.Exchange, "no exchange"))
}

// Name is how a verdict names a strategy: "the core", or "the
// <id> strategy".
func Name(e risk.StrategyEntry) string {
	if e.Form == risk.StrategyFormCore {
		return "the core"
	}
	return "the " + e.ID + " strategy"
}
