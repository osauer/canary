// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ProtectiveShort reports whether a holding carries short (bearish) delta
// and is therefore treated as a protective hedge: long puts, short calls, or
// short stock. Used only by the single-position reduce path (IncludeHedges
// opts a specific holding in deliberately); the portfolio sweep instead
// excludes opposite-sign-to-net positions structurally via dollar-delta
// sign-matching, with no separate hedge flag. When the broker delta is known
// we trust its sign; otherwise we fall back to the option right and position
// sign, which is deterministic and always present (Greeks can be nil
// off-hours). A nil delta on an option still classifies as a hedge so the
// exclusion fails safe toward protecting the position rather than silently
// exposing it to a trim.
func ProtectiveShort(row rpc.PositionView) bool {
	if row.Quantity == 0 {
		return false
	}
	if orderbook.WireSecType(row.SecType) == "OPT" {
		if row.Delta != nil {
			return *row.Delta < 0
		}
		right := strings.ToUpper(strings.TrimSpace(row.Right))
		return (right == "P" && row.Quantity > 0) || (right == "C" && row.Quantity < 0)
	}
	if row.Delta != nil {
		return *row.Delta < 0
	}
	return row.Quantity < 0
}

// Eligible scopes the discretionary trim to stocks/ETFs (long or short)
// and long options, matching the agreed feature scope. Short options are out of
// scope; daemon-generated theta/trailing proposals cover them.
func Eligible(row rpc.PositionView) bool {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case rpc.SecTypeOption, "OPT":
		return row.Quantity > 0
	case rpc.SecTypeStock, "STK", "ETF":
		return row.Quantity != 0
	default:
		return false
	}
}

// Find resolves the holding the trim acts on. ConID is the
// unambiguous key; a bare Symbol is accepted only when it matches exactly one
// stock position (options always require ConID because a symbol spans legs).
func Find(pos *rpc.PositionsResult, conID int, symbol string) (rpc.PositionView, []rpc.TradingBlocker) {
	if pos == nil {
		return rpc.PositionView{}, []rpc.TradingBlocker{{Code: "positions_unavailable", Message: "current positions are unavailable", Action: "Retry once the daemon has refreshed positions."}}
	}
	rows := make([]rpc.PositionView, 0, len(pos.Stocks)+len(pos.Options))
	rows = append(rows, pos.Stocks...)
	rows = append(rows, pos.Options...)
	if conID > 0 {
		for _, row := range rows {
			if row.ConID == conID {
				return row, nil
			}
		}
		return rpc.PositionView{}, []rpc.TradingBlocker{{Code: "position_not_found", Message: fmt.Sprintf("no held position matches con_id %d", conID), Action: "Refresh positions and choose a current holding."}}
	}
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" {
		return rpc.PositionView{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "reduce requires con_id or a stock symbol", Action: "Pass con_id (preferred) or a unique stock symbol."}}
	}
	var matches []rpc.PositionView
	for _, row := range pos.Stocks {
		if strings.EqualFold(strings.TrimSpace(row.Symbol), symbol) {
			matches = append(matches, row)
		}
	}
	switch len(matches) {
	case 0:
		return rpc.PositionView{}, []rpc.TradingBlocker{{Code: "position_not_found", Message: fmt.Sprintf("no held stock matches symbol %q", symbol), Action: "Pass con_id to target an option leg, or choose a current stock holding."}}
	case 1:
		return matches[0], nil
	default:
		return rpc.PositionView{}, []rpc.TradingBlocker{{Code: "ambiguous_symbol", Message: fmt.Sprintf("symbol %q matches %d stock positions", symbol, len(matches)), Action: "Pass con_id to disambiguate."}}
	}
}

// QuantityForPercent floors percent×|position| to whole units so the trim
// never rounds up into a flip, and treats 100 as an exact close. It returns a
// blocker when the position is not reducible or the percentage rounds to zero.
func QuantityForPercent(position float64, percent int) (int, []rpc.TradingBlocker) {
	posAbsInt, _ := orderbook.CloseQuantity(position)
	unit := "shares"
	if posAbsInt == 1 {
		unit = "share"
	}
	if posAbsInt < 1 {
		return 0, []rpc.TradingBlocker{{Code: "position_not_reducible", Message: "position magnitude is below one whole unit", Action: "There is nothing whole to reduce."}}
	}
	if percent <= 0 || percent > 100 {
		return 0, []rpc.TradingBlocker{{Code: "bad_request", Message: fmt.Sprintf("percent %d must be between 1 and 100", percent), Action: "Choose 25, 50, 75, or 100."}}
	}
	if percent >= 100 {
		return posAbsInt, nil
	}
	qty := int(math.Floor(float64(percent)/100.0*float64(posAbsInt) + 1e-9))
	if qty < 1 {
		return 0, []rpc.TradingBlocker{{Code: "percent_too_small", Message: fmt.Sprintf("reducing %d%% of %d %s rounds to zero units", percent, posAbsInt, unit), Action: "Choose a larger percentage, or 100% to close the position."}}
	}
	if qty > posAbsInt {
		qty = posAbsInt
	}
	return qty, nil
}
