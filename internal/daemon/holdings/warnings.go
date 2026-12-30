// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// FlagClosedOptionSession warns on every option row while the options market is
// closed.
func FlagClosedOptionSession(options []rpc.PositionView, now time.Time) {
	if len(options) == 0 || marketcal.USOptionsOpen(now) {
		return
	}
	for i := range options {
		p := &options[i]
		if HasWarning(p.WarningDetails, "options_closed") {
			continue
		}
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     "options_closed",
			Scope:    warningScope(*p),
			Severity: "info",
			Message:  "The regular U.S. listed-options data surface is outside its official session.",
			Impact:   "Option bid/ask, previous close, IV, and Greeks are closed-session context, not executable quotes, unless live fields landed; missing Greeks on a thinly quoted leg are expected here, not a data fault; SPX/VIX extended sessions do not guarantee a complete API surface.",
			Action:   "Use the account mark for held-position valuation; Greeks and the full quote/OI/IV surface normally return with the next options session.",
		})
	}
}

// FlagOptionMarkOutsideBidAsk warns on an option whose mark lies outside its own
// bid and ask.
func FlagOptionMarkOutsideBidAsk(options []rpc.PositionView) {
	for i := range options {
		p := &options[i]
		if p.OptionBid == nil || p.OptionAsk == nil {
			continue
		}
		bid, ask := *p.OptionBid, *p.OptionAsk
		if bid < 0 || ask <= 0 || bid > ask {
			continue
		}
		const eps = 1e-9
		if p.Mark+eps >= bid && p.Mark-eps <= ask {
			continue
		}
		p.MarkOutsideBidAsk = true
		scope := warningScope(*p)
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     "mark_outside_bid_ask",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Option valuation mark is outside the bid/ask range.",
			Impact:   "The account mark may be stale, model-derived, or not currently executable.",
			Action:   "Refresh during the regular option session and compare option_bid/option_ask before using the mark.",
		})
	}
}

// dollarForLotVenue is the primary exchange IBKR reports for a worthless
// stock it offers to take over for USD 1 ("Dollar for Lot").
const dollarForLotVenue = "DOLLR4LOT"

// FlagZeroValueStocks marks stock rows whose quote probe left them
// with zero marks and no quote fields as stale, adding one
// zero_value_stock_position data-quality warning. Numeric zeros are a
// data-quality flag, not authority: the row stays visible as unresolved
// exposure until a live quote or broker terminal evidence resolves it. On
// the Dollar for Lot venue the action says how to hand the position in.
func FlagZeroValueStocks(stocks []rpc.PositionView) {
	for i := range stocks {
		p := &stocks[i]
		if !LooksInactive(*p) {
			continue
		}
		if HasWarning(p.WarningDetails, bookdelta.ZeroValueStockCode) {
			continue
		}
		action := "Reconcile the holding with broker records before using it in risk or protection workflows."
		if strings.EqualFold(strings.TrimSpace(p.PrimaryExch), dollarForLotVenue) {
			action = "The broker offers to buy the whole position for USD 1. To accept, place a closing order for the full quantity in TWS and sign the broker's worthless-securities agreement there. The sale cannot be undone."
		}
		p.Stale = true
		p.StaleReason = "zero-value portfolio row; likely inactive or defunct"
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     bookdelta.ZeroValueStockCode,
			Scope:    p.Symbol,
			Severity: "data_quality",
			Message:  "Held stock position has nonzero quantity but zero mark and zero market value.",
			Impact:   "Unresolved exposure until a live quote or the broker's terminal non-reporting verdict resolves it; remains visible as account position truth.",
			Action:   action,
		})
	}
}

// HasWarning reports whether a row already carries a warning.
func HasWarning(warnings []rpc.DataWarning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func warningScope(p rpc.PositionView) string {
	parts := []string{strings.ToUpper(strings.TrimSpace(p.Symbol))}
	if p.Expiry != "" {
		parts = append(parts, p.Expiry)
	}
	if p.Right != "" {
		parts = append(parts, strings.ToUpper(p.Right))
	}
	if p.Strike > 0 {
		parts = append(parts, strconv.FormatFloat(p.Strike, 'f', -1, 64))
	}
	return strings.Join(parts, " ")
}

// LooksInactive reports a held stock row on which every price reads zero.
func LooksInactive(row rpc.PositionView) bool {
	return row.Mark <= 0 &&
		row.ValuationMark <= 0 &&
		row.MarketValue == 0 &&
		(row.QuotePrice == nil || *row.QuotePrice <= 0) &&
		(row.Bid == nil || *row.Bid <= 0) &&
		(row.Ask == nil || *row.Ask <= 0)
}

// Defunct reports a stock the broker reports as having no market (terminal
// non-reporting) and values at zero: it carries no exposure, so it neither
// blocks the book's reduction nor is reduced. A zero mark without that
// verdict is still unknown exposure and blocks.
func Defunct(row rpc.PositionView) bool {
	return !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") && row.QuoteExpectation == rpc.QuoteExpectationNone &&
		row.QuoteExpectationReason == rpc.QuoteExpectationReasonTerminal && row.MarketValue == 0 && (row.MarketValueBase == nil || *row.MarketValueBase == 0)
}
