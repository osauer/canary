// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// MarkoutMinutes is the regular-session time from a fill to its first target.
const MarkoutMinutes = 30 * time.Minute

// sessionSearch bounds calendar walks; a longer exchange closure than this
// leaves the target missing instead of guessing.
const sessionSearch = 14

// execTimeSkew bounds how far a broker execution time may sit after its local
// receipt before it is distrusted as malformed.
const execTimeSkew = time.Minute

// MarkoutEligible accepts executions of orders Canary placed through
// its own preview path. Manual TWS orders, bypass-preview flows and
// instruments other than stocks and options are not entry evidence.
func MarkoutEligible(ev orderbook.OrderJournalEvent) bool {
	if ev.Type != orderbook.OrderJournalEventStatusUpdated || strings.TrimSpace(ev.ExecID) == "" || strings.TrimSpace(ev.OrderRef) == "" {
		return false
	}
	if strings.TrimSpace(ev.PreviewTokenID) == "" || ev.BypassPreview {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(ev.SecType)) {
	case "STK", "OPT":
		return true
	default:
		return false
	}
}

// MarkoutTargets derives both horizons for one execution from the
// journal event's own execution fields: ExecShares and ExecSide are this
// execution's quantity and broker side, LastFillPrice its price, while Filled
// stays the order's cumulative quantity. A fill
// whose identity, quantity, price or calendar cannot be proven yields missing
// targets with the failing condition; nothing is estimated.
func MarkoutTargets(ev orderbook.OrderJournalEvent, cal *marketcal.Calendar, now time.Time) []rpc.SetupMarkoutTarget {
	base := rpc.SetupMarkoutTarget{
		OrderRef: strings.TrimSpace(ev.OrderRef), ExecID: strings.TrimSpace(ev.ExecID), Status: rpc.SetupMarkoutPending,
		Mode: strings.ToLower(strings.TrimSpace(ev.Mode)),
		Contract: rpc.ContractParams{
			ConID: ev.ConID, Symbol: strings.ToUpper(strings.TrimSpace(ev.Symbol)), SecType: strings.ToUpper(strings.TrimSpace(ev.SecType)),
			Exchange: strings.TrimSpace(ev.Exchange), PrimaryExch: strings.TrimSpace(ev.PrimaryExch), Currency: strings.ToUpper(strings.TrimSpace(ev.Currency)),
			LocalSymbol: strings.TrimSpace(ev.LocalSymbol), TradingClass: strings.TrimSpace(ev.TradingClass),
			Expiry: strings.TrimSpace(ev.Expiry), Strike: ev.Strike, Right: strings.ToUpper(strings.TrimSpace(ev.Right)), Multiplier: ev.Multiplier,
		},
		FillQuantity: ev.ExecShares, FillPrice: ev.LastFillPrice, CommissionStatus: "not_recorded",
		ScheduledAt: now.UTC(), Currency: strings.ToUpper(strings.TrimSpace(ev.Currency)),
	}
	if base.Contract.SecType == "STK" {
		base.Contract.Multiplier = 1
	}
	base.Side = sideOf(ev)
	switch base.Side {
	case rpc.OrderActionBuy:
		base.MarkSide = "bid"
	case rpc.OrderActionSell:
		base.MarkSide = "ask"
	}
	base.FillAt, base.FillTimeSource = fillTime(ev)
	targets := []rpc.SetupMarkoutTarget{base, base}
	targets[0].Horizon, targets[1].Horizon = rpc.SetupMarkoutHorizonT30, rpc.SetupMarkoutHorizonNextClose
	reason := ""
	switch {
	case base.Contract.ConID <= 0 || base.Contract.Symbol == "":
		reason = "contract_identity_unknown"
	case base.Contract.SecType == "OPT" && (base.Contract.Multiplier <= 0 || base.Contract.Expiry == "" || base.Contract.Right == "" || base.Contract.Strike <= 0):
		reason = "option_identity_incomplete"
	case base.Currency == "":
		reason = "currency_unknown"
	case base.Side == "":
		reason = "fill_side_unknown"
	case !positiveFinite(base.FillQuantity):
		reason = "fill_quantity_unknown"
	case !positiveFinite(base.FillPrice):
		reason = "fill_price_unknown"
	}
	if reason != "" {
		for i := range targets {
			targets[i] = MissingMarkout(targets[i], reason, now)
		}
		return targets
	}
	market, ok := sessionMarket(base.Contract)
	if !ok {
		for i := range targets {
			targets[i] = MissingMarkout(targets[i], "exchange_calendar_unsupported", now)
		}
		return targets
	}
	for i := range targets {
		targets[i].Calendar = string(market)
		var at time.Time
		var ok bool
		if targets[i].Horizon == rpc.SetupMarkoutHorizonT30 {
			at, ok = regularMinutesAfter(cal, market, base.FillAt, MarkoutMinutes)
		} else {
			at, ok = nextClose(cal, market, base.FillAt)
		}
		switch {
		case !ok:
			targets[i] = MissingMarkout(targets[i], "exchange_calendar_unavailable", now)
		case !now.Before(at):
			targets[i].TargetAt = at.UTC()
			targets[i] = MissingMarkout(targets[i], "scheduled_after_target", now)
		default:
			targets[i].TargetAt = at.UTC()
		}
	}
	return targets
}

// sessionMarket selects the regular-session calendar. Options use the US
// equity session (09:30-16:00 ET), the single-name listed-option session; the
// generic options calendar closes at 16:15 for index classes, when single-name
// books are already closed and a receipt would look current.
func sessionMarket(c rpc.ContractParams) (marketcal.Market, bool) {
	if c.SecType == "OPT" {
		if c.Currency != "USD" {
			return "", false
		}
		return marketcal.MarketUSEquity, true
	}
	return quotes.SessionMarket(c)
}

func sideOf(ev orderbook.OrderJournalEvent) string {
	switch strings.ToUpper(strings.TrimSpace(ev.ExecSide)) {
	case "BOT", "BUY":
		return rpc.OrderActionBuy
	case "SLD", "SELL":
		return rpc.OrderActionSell
	}
	switch strings.ToUpper(strings.TrimSpace(ev.Action)) {
	case "BUY":
		return rpc.OrderActionBuy
	case "SELL":
		return rpc.OrderActionSell
	}
	return ""
}

// fillTime prefers the broker execution time when it carries an
// explicit zone; otherwise the durable local receipt anchors the schedule and
// the source says so.
func fillTime(ev orderbook.OrderJournalEvent) (time.Time, string) {
	receipt := ev.At.UTC()
	if at, ok := orderbook.ParseExecTime(ev.ExecTime); ok && (receipt.IsZero() || !at.After(receipt.Add(execTimeSkew))) {
		return at.UTC(), "broker_exec_time"
	}
	return receipt, "journal_receipt"
}

func tradingWindows(s marketcal.Session) []marketcal.Window {
	if s.State != marketcal.StateRegular && s.State != marketcal.StateEarlyClose {
		return nil
	}
	if len(s.Windows) > 0 {
		return s.Windows
	}
	if s.Open.IsZero() || !s.Close.After(s.Open) {
		return nil
	}
	return []marketcal.Window{{Open: s.Open, Close: s.Close}}
}

// nextDay returns local midnight of the date after session s.
func nextDay(s marketcal.Session) (time.Time, bool) {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation(time.DateOnly, s.Date, loc)
	if err != nil {
		return time.Time{}, false
	}
	return day.AddDate(0, 0, 1), true
}

// regularMinutesAfter counts only scheduled regular-session time
// from start, carrying the remainder across closes, breaks, weekends and
// holidays to the next open. A fill outside the session starts counting at the
// next open. Unknown calendar coverage fails.
func regularMinutesAfter(cal *marketcal.Calendar, market marketcal.Market, start time.Time, span time.Duration) (time.Time, bool) {
	if cal == nil || start.IsZero() || span <= 0 {
		return time.Time{}, false
	}
	at, remaining := start, span
	for range sessionSearch {
		s, err := cal.SessionAt(market, at)
		if err != nil || s.State == marketcal.StateUnknown {
			return time.Time{}, false
		}
		for _, w := range tradingWindows(s) {
			if !at.Before(w.Close) {
				continue
			}
			from := w.Open
			if at.After(from) {
				from = at
			}
			avail := w.Close.Sub(from)
			if avail >= remaining {
				return from.Add(remaining), true
			}
			remaining -= avail
			at = w.Close
		}
		next, ok := nextDay(s)
		if !ok {
			return time.Time{}, false
		}
		at = next
	}
	return time.Time{}, false
}

// nextClose returns the scheduled close of the first regular
// session that opens after the fill: the next session for a fill during or
// after a session, and that day's session for a fill before its open.
func nextClose(cal *marketcal.Calendar, market marketcal.Market, fill time.Time) (time.Time, bool) {
	if cal == nil || fill.IsZero() {
		return time.Time{}, false
	}
	at := fill
	for range sessionSearch {
		s, err := cal.SessionAt(market, at)
		if err != nil || s.State == marketcal.StateUnknown {
			return time.Time{}, false
		}
		if windows := tradingWindows(s); len(windows) > 0 && windows[0].Open.After(fill) {
			return windows[len(windows)-1].Close, true
		}
		next, ok := nextDay(s)
		if !ok {
			return time.Time{}, false
		}
		at = next
	}
	return time.Time{}, false
}
